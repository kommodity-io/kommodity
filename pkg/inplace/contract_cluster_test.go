//nolint:contextcheck // Requests use the context of the test, which its helpers carry.
package inplace_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	provisionTimeout = 8 * time.Minute
	upgradeTimeout   = 25 * time.Minute

	infraVersion = infraGroup + "/v1beta1"

	threeReplicas = 3
)

// release is what a user asks for.
type release struct {
	talos      string
	kubernetes string
	installer  string
	serverType string
}

// testCluster is a cluster in kommodity with fake servers behind it.
type testCluster struct {
	t        *testing.T
	server   *kommodity
	name     string
	number   int
	replicas int32
	strategy string
	// onDelete holds the roles whose rollout strategy is OnDelete: true for the control plane, false for the pool.
	onDelete map[bool]bool
	workload *workloadCluster
	journal  *journal

	// identities are the machines after provisioning: name to UID and provider ID.
	identities map[string]string

	mutex sync.Mutex
	nodes map[string]*talosNode
	// seen are all machines that ever existed.
	seen map[string]string
	// overlaps are moments with more than one machine of a role in an update.
	overlaps []string
}

// newCluster creates a cluster and waits until all its machines run. The number selects its loopback addresses.
func newCluster(
	t *testing.T,
	server *kommodity,
	name string,
	number int,
	replicas int32,
	strategy string,
	first release,
) *testCluster {
	t.Helper()

	cluster := &testCluster{
		t: t, server: server, name: name, number: number, replicas: replicas, strategy: strategy,
		workload: newWorkloadCluster(), journal: &journal{},
		onDelete: map[bool]bool{},
		nodes:    map[string]*talosNode{}, seen: map[string]string{}, identities: map[string]string{},
	}

	cluster.create()
	cluster.setPool(first)
	cluster.setControlPlane(first)
	cluster.workload.serve(t, cluster.address(1), server.kubernetesAuthority(t, name))

	authority := server.talosAuthority(t, name)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		for ctx.Err() == nil {
			cluster.provision(ctx, authority)
			cluster.observe(ctx)
			time.Sleep(slowPoll)
		}
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	cluster.waitFor(provisionTimeout, "all machines to run", func() bool { return cluster.settled(first) })

	for _, machine := range cluster.machines() {
		cluster.identities[machine.Name] = identity(&machine)
	}

	require.Len(t, cluster.identities, int(2*replicas))
	t.Logf("%s: %d machines run Talos %s and Kubernetes %s", name, 2*replicas, first.talos, first.kubernetes)

	return cluster
}

func identity(machine *clusterv1.Machine) string {
	return string(machine.UID) + " " + machine.Spec.ProviderID
}

func (c *testCluster) address(host int) string {
	return fmt.Sprintf("127.87.%d.%d", c.number, host)
}

func (c *testCluster) meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Namespace: namespace, Name: name, Labels: map[string]string{clusterv1.ClusterNameLabel: c.name},
	}
}

func (c *testCluster) apply(object ctrlclient.Object) {
	c.t.Helper()

	c.server.eventually(c.t, func() error {
		object.SetResourceVersion("")

		return ctrlclient.IgnoreAlreadyExists(c.server.client.Create(c.t.Context(), object))
	})
}

func (c *testCluster) create() {
	c.t.Helper()

	infra := &unstructured.Unstructured{Object: map[string]any{
		specField: map[string]any{
			"controlPlaneRegions":      []any{"fsn1"},
			"controlPlaneLoadBalancer": map[string]any{"enabled": false},
			"controlPlaneEndpoint":     map[string]any{"host": c.address(1), "port": int64(workloadPort)},
			"hetznerSecretRef":         map[string]any{nameField: "hetzner", "key": map[string]any{"hcloudToken": "hcloud"}},
			"sshKeys":                  map[string]any{},
		},
	}}
	infra.SetAPIVersion(infraVersion)
	infra.SetKind("HetznerCluster")
	infra.SetNamespace(namespace)
	infra.SetName(c.name)
	// Paused, so that the Hetzner provider leaves this cluster to the test.
	infra.SetAnnotations(map[string]string{clusterv1.PausedAnnotation: yes})
	c.apply(infra)
	c.patchStatus(infra, map[string]any{"ready": true})

	c.apply(&clusterv1.Cluster{
		ObjectMeta: c.meta(c.name),
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: controlplanev1.GroupVersion.Group, Kind: "TalosControlPlane", Name: c.controlPlaneName(),
			},
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infraGroup, Kind: "HetznerCluster", Name: c.name,
			},
		},
	})

	// One second without a Ready Node and the machine is replaced, unless the update keeps the health check away.
	timeout := int32(1)
	c.apply(&clusterv1.MachineHealthCheck{
		ObjectMeta: c.meta(c.name),
		Spec: clusterv1.MachineHealthCheckSpec{
			ClusterName: c.name,
			Selector:    metav1.LabelSelector{MatchLabels: map[string]string{clusterv1.ClusterNameLabel: c.name}},
			Checks: clusterv1.MachineHealthCheckChecks{
				UnhealthyNodeConditions: []clusterv1.UnhealthyNodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionFalse, TimeoutSeconds: &timeout},
				},
			},
		},
	})
}

func (c *testCluster) controlPlaneName() string { return c.name + "-control-plane" }

func (c *testCluster) poolName() string { return c.name + "-workers" }

func (c *testCluster) patchStatus(object *unstructured.Unstructured, fields map[string]any) {
	patch, err := json.Marshal(map[string]any{statusField: fields})
	require.NoError(c.t, err)

	c.server.eventually(c.t, func() error {
		return c.server.client.Status().Patch(c.t.Context(), object,
			ctrlclient.RawPatch("application/merge-patch+json", patch))
	})
}

func (c *testCluster) annotations() map[string]string {
	if c.strategy == "" {
		return nil
	}

	return map[string]string{inplace.UpgradeStrategyAnnotation: c.strategy}
}

// serverTemplate creates the server template of a release. Its name changes with its content, as in the Helm chart.
func (c *testCluster) serverTemplate(role string, wanted release) clusterv1.ContractVersionedObjectReference {
	name := strings.ToLower(strings.Join([]string{c.name, role, wanted.talos, wanted.serverType}, "-"))
	template := &unstructured.Unstructured{Object: map[string]any{
		specField: map[string]any{"template": map[string]any{
			// Paused, so that the Hetzner provider leaves the servers to the test.
			metadataField: map[string]any{"annotations": map[string]any{clusterv1.PausedAnnotation: yes}},
			specField: map[string]any{
				typeField: wanted.serverType, imageNameField: "talos-" + wanted.talos,
				"publicNetwork": map[string]any{"enableIPv4": true, "enableIPv6": true},
			},
		}},
	}}
	template.SetAPIVersion(infraVersion)
	template.SetKind(kindHCloudMachine + "Template")
	template.SetNamespace(namespace)
	template.SetName(name)
	c.apply(template)

	return clusterv1.ContractVersionedObjectReference{APIGroup: infraGroup, Kind: template.GetKind(), Name: name}
}

func (r release) config(role string) bootstrapv1.TalosConfigSpec {
	return bootstrapv1.TalosConfigSpec{
		GenerateType: role,
		TalosVersion: r.talos,
		StrategicPatches: []string{
			"machine:\n  env:\n    LOG_LEVEL: warn\n",
			"apiVersion: v1alpha1\nkind: UnattendedInstallConfig\ninstaller:\n  image: \"" + r.installer + "\"\n" +
				"provisioning:\n  diskSelector:\n    match: system_disk\n  wipe: false\n",
		},
	}
}

func (c *testCluster) setControlPlane(wanted release) {
	c.t.Helper()

	reference := c.serverTemplate("control-plane", wanted)
	controlPlane := &controlplanev1.TalosControlPlane{}
	controlPlane.ObjectMeta = c.meta(c.controlPlaneName())
	surge := intstr.FromInt32(1)

	c.change(controlPlane, func() {
		controlPlane.Annotations = c.annotations()
		controlPlane.Spec.Replicas = &c.replicas
		controlPlane.Spec.RolloutStrategy = &controlplanev1.RolloutStrategy{
			Type: controlplanev1.RollingUpdateStrategyType, RollingUpdate: &controlplanev1.RollingUpdate{MaxSurge: &surge},
		}

		if c.onDelete[true] {
			controlPlane.Spec.RolloutStrategy = &controlplanev1.RolloutStrategy{Type: controlplanev1.OnDeleteStrategyType}
		}

		controlPlane.Spec.Version = wanted.kubernetes
		controlPlane.Spec.MachineTemplate.Spec.InfrastructureRef = reference
		controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig = wanted.config("controlplane")
		controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig.Hostname.Source = "InfrastructureName"
	})
}

func (c *testCluster) setPool(wanted release) {
	c.t.Helper()

	reference := c.serverTemplate("worker", wanted)
	name := fmt.Sprintf("%s-worker-%d", c.name, time.Now().UnixNano())
	config := wanted.config("worker")
	config.Hostname.Source = "InfrastructureName"
	c.apply(&bootstrapv1.TalosConfigTemplate{
		ObjectMeta: c.meta(name),
		Spec:       bootstrapv1.TalosConfigTemplateSpec{Template: bootstrapv1.TalosConfigTemplateResource{Spec: config}},
	})

	labels := map[string]string{clusterv1.ClusterNameLabel: c.name, clusterv1.MachineDeploymentNameLabel: c.poolName()}
	zero, one := intstr.FromInt32(0), intstr.FromInt32(1)
	deployment := &clusterv1.MachineDeployment{ObjectMeta: c.meta(c.poolName())}
	c.change(deployment, func() {
		deployment.Annotations = c.annotations()
		deployment.Spec.ClusterName = c.name
		deployment.Spec.Replicas = &c.replicas
		deployment.Spec.Selector = metav1.LabelSelector{MatchLabels: labels}
		deployment.Spec.Rollout.Strategy.Type = clusterv1.RollingUpdateMachineDeploymentStrategyType
		deployment.Spec.Rollout.Strategy.RollingUpdate.MaxSurge = &zero
		deployment.Spec.Rollout.Strategy.RollingUpdate.MaxUnavailable = &one

		if c.onDelete[false] {
			deployment.Spec.Rollout.Strategy = clusterv1.MachineDeploymentRolloutStrategy{
				Type: clusterv1.OnDeleteMachineDeploymentStrategyType,
			}
		}

		deployment.Spec.Template.Labels = labels
		deployment.Spec.Template.Spec = clusterv1.MachineSpec{
			ClusterName: c.name, Version: wanted.kubernetes, InfrastructureRef: reference,
			Bootstrap: clusterv1.Bootstrap{ConfigRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: bootstrapGroup, Kind: "TalosConfigTemplate", Name: name,
			}},
		}
	})
}

// change creates an object or patches it, as Helm does.
func (c *testCluster) change(object ctrlclient.Object, mutate func()) {
	c.t.Helper()

	c.server.eventually(c.t, func() error {
		err := c.server.client.Get(c.t.Context(), ctrlclient.ObjectKeyFromObject(object), object)
		if apierrors.IsNotFound(err) {
			mutate()

			return c.server.client.Create(c.t.Context(), object)
		}

		if err != nil {
			return err //nolint:wrapcheck // Only logged.
		}

		original, _ := object.DeepCopyObject().(ctrlclient.Object)

		mutate()

		return c.server.client.Patch(c.t.Context(), object, ctrlclient.MergeFrom(original))
	})
}

func (c *testCluster) controlPlane() *controlplanev1.TalosControlPlane {
	controlPlane := &controlplanev1.TalosControlPlane{}
	_ = c.server.client.Get(c.t.Context(),
		ctrlclient.ObjectKey{Namespace: namespace, Name: c.controlPlaneName()}, controlPlane)

	return controlPlane
}

func (c *testCluster) deployment() *clusterv1.MachineDeployment {
	deployment := &clusterv1.MachineDeployment{}
	_ = c.server.client.Get(c.t.Context(), ctrlclient.ObjectKey{Namespace: namespace, Name: c.poolName()}, deployment)

	return deployment
}

func (c *testCluster) machines() []clusterv1.Machine {
	machines := &clusterv1.MachineList{}
	_ = c.server.client.List(c.t.Context(), machines, ctrlclient.InNamespace(namespace),
		ctrlclient.MatchingLabels{clusterv1.ClusterNameLabel: c.name})

	return machines.Items
}

// provision plays the Hetzner provider and the servers: a new HCloudMachine gets a server that boots the image of its
// template with the bootstrap data of its Machine, and a deleted one loses it.
func (c *testCluster) provision(ctx context.Context, authority certificateAuthority) {
	servers := &unstructured.UnstructuredList{}
	servers.SetAPIVersion(infraVersion)
	servers.SetKind(kindHCloudMachine + "List")

	err := c.server.client.List(ctx, servers, ctrlclient.InNamespace(namespace),
		ctrlclient.MatchingLabels{clusterv1.ClusterNameLabel: c.name})
	if err != nil {
		return
	}

	machines := c.machines()

	for index := range servers.Items {
		server := &servers.Items[index]

		c.mutex.Lock()
		_, exists := c.nodes[server.GetName()]
		c.mutex.Unlock()

		position := slices.IndexFunc(machines, func(machine clusterv1.Machine) bool {
			return machine.Spec.InfrastructureRef.Name == server.GetName() && machine.Spec.Bootstrap.DataSecretName != nil
		})
		if exists || position < 0 || !server.GetDeletionTimestamp().IsZero() {
			continue
		}

		c.boot(server, &machines[position], authority)
	}
}

func (c *testCluster) boot(
	server *unstructured.Unstructured,
	machine *clusterv1.Machine,
	authority certificateAuthority,
) {
	_, kubernetes, err := wantedOf(c.server.secret(c.t, *machine.Spec.Bootstrap.DataSecretName).Data["value"])
	if !assert.NoError(c.t, err) { //nolint:testifylint // Not on the goroutine of the test.
		return
	}

	image, _, _ := unstructured.NestedString(server.Object, specField, imageNameField)

	c.mutex.Lock()
	host := len(c.nodes) + 2
	node := &talosNode{
		name: server.GetName(), address: c.address(host), controlPlane: util.IsControlPlaneMachine(machine),
		workload: c.workload, journal: c.journal, members: c.members,
		talos: strings.TrimPrefix(image, "talos-"), schematic: testSchematic, kubernetes: kubernetes,
	}
	c.nodes[node.name] = node
	c.mutex.Unlock()

	providerID := fmt.Sprintf("hcloud://%d%03d", c.number, host)

	c.workload.setNode(nodeReport{name: node.name, controlPlane: node.controlPlane, providerID: providerID})
	startTalosNode(c.t, node, authority)

	patch := []byte(`{"spec":{"providerID":"` + providerID + `"}}`)

	c.server.eventually(c.t, func() error {
		return c.server.client.Patch(c.t.Context(), server, ctrlclient.RawPatch("application/merge-patch+json", patch))
	})
	c.patchStatus(server, map[string]any{
		"ready": true, "addresses": []any{map[string]any{typeField: "InternalIP", "address": node.address}},
		"conditions": []any{map[string]any{
			typeField: "Ready", statusField: "True", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
		}},
	})
}

// members are the nodes that run etcd.
func (c *testCluster) members() []string {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	var names []string

	for name, node := range c.nodes {
		node.mutex.Lock()
		if node.controlPlane && !node.left {
			names = append(names, name)
		}
		node.mutex.Unlock()
	}

	slices.Sort(names)

	return names
}

// observe records every machine that exists and how many are updated at once.
func (c *testCluster) observe(_ context.Context) {
	updating := map[bool][]string{}
	machines := c.machines()

	c.mutex.Lock()
	defer c.mutex.Unlock()

	for index := range machines {
		machine := &machines[index]
		c.seen[machine.Name] = identity(machine)

		if hasKey(machine.Annotations, inProgress) {
			controlPlane := util.IsControlPlaneMachine(machine)
			updating[controlPlane] = append(updating[controlPlane], machine.Name)
		}
	}

	for _, names := range updating {
		if len(names) > 1 {
			c.overlaps = append(c.overlaps, strings.Join(names, " and "))
		}
	}
}

// settled reports whether all machines run a release and nothing is left to do.
func (c *testCluster) settled(wanted release) bool {
	machines := c.machines()
	if len(machines) != int(2*c.replicas) {
		return false
	}

	for index := range machines {
		machine := &machines[index]

		c.mutex.Lock()
		node := c.nodes[machine.Spec.InfrastructureRef.Name]
		c.mutex.Unlock()

		if node == nil || !node.runs(wanted) || machine.Spec.Version != wanted.kubernetes || !quiet(machine) {
			return false
		}
	}

	controlPlane, deployment := c.controlPlane(), c.deployment()

	return !conditions.IsFalse(controlPlane, string(controlplanev1.MachinesSpecUpToDateCondition)) &&
		controlPlane.Status.ObservedGeneration == controlPlane.Generation &&
		conditions.IsFalse(deployment, clusterv1.MachineDeploymentRollingOutCondition) &&
		deployment.Status.ObservedGeneration == deployment.Generation
}

// quiet reports whether a machine is ready and carries no trace of an update.
func quiet(machine *clusterv1.Machine) bool {
	for _, annotation := range []string{inProgress, inplace.StartedAnnotation, skipRemediation} {
		if hasKey(machine.Annotations, annotation) {
			return false
		}
	}

	// Cluster API writes the conditions of a new machine before its spec.
	return machine.Spec.ProviderID != "" && machine.DeletionTimestamp.IsZero() &&
		conditions.IsTrue(machine, clusterv1.MachineUpToDateCondition) &&
		conditions.IsTrue(machine, clusterv1.MachineReadyCondition)
}

func (n *talosNode) runs(wanted release) bool {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	return !n.down && n.talos == wanted.talos && n.kubernetes == wanted.kubernetes
}

func (c *testCluster) waitFor(timeout time.Duration, what string, condition func() bool) {
	c.t.Helper()

	deadline := time.Now().Add(timeout)

	for !condition() {
		if time.Now().After(deadline) {
			c.dump()
			require.Fail(c.t, c.name+": timed out waiting for "+what)
		}

		time.Sleep(slowPoll)
	}
}

// dump logs the state of a cluster that is stuck.
func (c *testCluster) dump() {
	for _, condition := range c.controlPlane().Status.Conditions {
		c.t.Logf("%s: control plane %s=%s %s: %s",
			c.name, condition.Type, condition.Status, condition.Reason, condition.Message)
	}

	for _, condition := range c.deployment().Status.Conditions {
		c.t.Logf("%s: pool %s=%s %s: %s", c.name, condition.Type, condition.Status, condition.Reason, condition.Message)
	}

	for _, machine := range c.machines() {
		c.t.Logf("%s: machine %s %v", c.name, machine.Name, machine.Annotations)

		for _, condition := range machine.Status.Conditions {
			if condition.Status != metav1.ConditionTrue || condition.Type == clusterv1.MachineUpdatingCondition {
				c.t.Logf("%s:   %s=%s %s: %s", c.name, condition.Type, condition.Status, condition.Reason, condition.Message)
			}
		}
	}

	c.report()
}

// report logs what happened on the nodes.
func (c *testCluster) report() {
	for _, event := range c.journal.all() {
		role := "worker"
		if event.controlPlane {
			role = "control plane"
		}

		c.t.Logf("%s: %s %-13s %s %s", c.name, event.at.Format("15:04:05"), role, event.node, event.what)
	}
}

// assertSameMachines checks that no machine was created, deleted or moved to another server.
func (c *testCluster) assertSameMachines() {
	c.t.Helper()

	c.mutex.Lock()
	defer c.mutex.Unlock()

	assert.Equal(c.t, c.identities, c.seen, "machines were replaced")
	assert.Empty(c.t, c.overlaps, "machines of one role were updated at the same time")
}

// assertOrder checks that nodes were worked on one after the other, control plane first, and returns their number.
func (c *testCluster) assertOrder() {
	c.t.Helper()

	var (
		order         []string
		workerStarted bool
	)

	for _, event := range c.journal.all() {
		if event.controlPlane {
			assert.False(c.t, workerStarted, "%s of control plane node %s after a worker started", event.what, event.node)
		} else {
			workerStarted = true
		}

		if len(order) == 0 || order[len(order)-1] != event.node {
			order = append(order, event.node)
		}
	}

	assert.Len(c.t, order, int(2*c.replicas), "nodes were not updated one after the other: %v", order)
}

// events counts what happened per node.
func (c *testCluster) events(what string) map[string]int {
	counts := map[string]int{}

	for _, event := range c.journal.all() {
		if event.what == what {
			counts[event.node]++
		}
	}

	return counts
}
