//nolint:cyclop,funcorder,lll,wrapcheck,varnamelen // Errors go to the clients under test as they are.
package inplace_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blang/semver/v4"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	talosconfigcontract "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	simulatedCluster = "demo"
	// maxHosts is more servers than any simulation creates.
	maxHosts = 40

	rebootVariable = "NEEDS_REBOOT"

	actorUser  = "user"
	actorCloud = "cloud"

	tick = 5 * time.Second
	// settleTime is how long a finished cluster is watched for something that should not happen any more.
	settleTime = 12 * time.Minute
	// startTime is how long a new cluster may take.
	startTime = time.Hour
	// idleTime is after how long without an install or a reboot an upgrade that has a reason to be blocked is over.
	idleTime = time.Hour
	// patience is how long an upgrade may take after the last fault, for each machine and in total.
	patiencePerMachine = 75 * time.Minute
	patience           = 3 * time.Hour
)

// simulatedRelease is what a user asks for a role.
type simulatedRelease struct {
	Talos      string `json:"talos"`
	Kubernetes string `json:"kubernetes"`
	Flavour    string `json:"flavour"`
	RebootKey  string `json:"rebootKey,omitempty"`
	ServerType string `json:"serverType,omitempty"`
}

func (r simulatedRelease) versions() inplace.Versions {
	return inplace.Versions{Talos: r.Talos, Kubernetes: r.Kubernetes}
}

func (r simulatedRelease) String() string {
	text := r.Talos + "/" + r.Kubernetes
	if r.Flavour != flavourGood {
		text += " " + r.Flavour
	}

	if r.RebootKey != "" {
		text += " reboot-key=" + r.RebootKey
	}

	if r.ServerType != "" {
		text += " type=" + r.ServerType
	}

	return text
}

type violation struct {
	rule string
	text string
}

// world is one simulation: a cluster, its servers, and the kommodity processes that look after it. Everything runs in
// one synctest bubble, so hours of upgrades take seconds.
type world struct {
	plan      *simulationPlan
	id        string
	ctx       context.Context //nolint:containedctx // The life of the simulation.
	stop      context.CancelFunc
	routines  sync.WaitGroup
	began     time.Time
	lastStep  time.Time
	simulated time.Duration
	outcome   string
	api       *simulatedAPI
	workloads *workloadCluster
	authority simulationAuthority
	started   int
	launching bool

	mutex           sync.Mutex
	random          map[string]uint64
	trace           []string
	violations      []violation
	failed          chan struct{}
	running         []*process
	nodes           []*simulatedNode
	etcdStarted     bool
	wanted          map[bool]simulatedRelease // By control plane or not.
	history         map[bool][]simulatedRelease
	templates       int
	checks          *invariants
	active          map[string]bool // Faults that are on, by name.
	failingInstalls int
	rollbacks       int
}

// simulationRegistry holds the installers of all versions and flavours, for all simulations.
type simulationImages struct {
	backend  http.Handler
	byDigest map[string]installer
}

func (r simulatedRelease) installerImage(world string) string {
	return world + registryDomain + "/" + r.Flavour + "/hcloud-installer/" + testSchematic + ":" + r.Talos
}

func (w *world) installerOf(reference string) *installer {
	if w.isActive(faultRegistry) {
		return nil
	}

	reference = strings.TrimPrefix(reference, w.id+registryDomain+"/")
	flavour, rest, _ := strings.Cut(reference, "/")

	if _, digest, pinned := strings.Cut(rest, "@"); pinned {
		found, exists := installerImages().byDigest[flavour+"@"+digest]
		if !exists {
			return nil
		}

		return &found
	}

	found := installer{version: tagOf(rest), flavour: flavour}

	return &found
}

func (w *world) registry(request *http.Request) (*http.Response, error) {
	if !sleep(request.Context(), w.span("registry", 5*time.Millisecond, time.Second)) {
		return nil, request.Context().Err()
	}

	if w.isActive(faultRegistry) {
		return nil, errRefused
	}

	return inProcess{handler: installerImages().backend}.RoundTrip(request)
}

// draw is the next pseudo-random number of a stream. Streams are independent, so that one goroutine that is faster
// than another does not change what the other one draws.
func (w *world) draw(stream string) uint64 {
	w.mutex.Lock()
	w.random[stream]++
	count := w.random[stream]
	w.mutex.Unlock()

	return mix(w.plan.Seed, stream, count)
}

func mix(seed uint64, stream string, count uint64) uint64 {
	hash := fnv.New64a()
	_, _ = fmt.Fprintf(hash, "%d %s %d", seed, stream, count)
	value := hash.Sum64()
	value ^= value >> 33
	value *= 0xff51afd7ed558ccd
	value ^= value >> 33

	return value
}

func (w *world) chance(stream string, percent int) bool {
	return percent > 0 && w.draw(stream)%100 < uint64(percent)
}

func (w *world) span(stream string, shortest time.Duration, longest time.Duration) time.Duration {
	return shortest + time.Duration(w.draw(stream)%uint64(longest-shortest)) //nolint:gosec // Positive.
}

func (w *world) pause(stream string, shortest time.Duration, longest time.Duration) bool {
	return sleep(w.ctx, w.span(stream, shortest, longest))
}

func (w *world) spawn(work func()) {
	w.routines.Go(work)
}

func (w *world) logf(format string, arguments ...any) {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	w.trace = append(w.trace, w.clock()+" "+fmt.Sprintf(format, arguments...))
}

func (w *world) clock() string {
	since := time.Since(w.began).Round(time.Millisecond * 100)

	return fmt.Sprintf("%8.1fs", since.Seconds())
}

// failf records a broken invariant and ends the simulation.
func (w *world) failf(rule string, format string, arguments ...any) {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	text := fmt.Sprintf(format, arguments...)
	w.violations = append(w.violations, violation{rule: rule, text: text})
	w.trace = append(w.trace, w.clock()+" VIOLATION "+rule+": "+text)

	if len(w.violations) == 1 {
		close(w.failed)
	}
}

func (w *world) isActive(fault string) bool {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	return w.active[fault]
}

func (w *world) setActive(fault string, active bool) {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	w.active[fault] = active
}

func (w *world) allNodes() []*simulatedNode {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	return slices.Clone(w.nodes)
}

func (w *world) nodeAt(host int) *simulatedNode {
	for _, node := range w.allNodes() {
		if node.host == host {
			return node
		}
	}

	return nil
}

func (w *world) bootstrapped() bool {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	return w.etcdStarted
}

func (w *world) bootstrap() {
	w.mutex.Lock()
	defer w.mutex.Unlock()

	w.etcdStarted = true
}

func (w *world) joinAll() {
	for _, node := range w.allNodes() {
		node.mutex.Lock()
		boots := node.boots
		node.mutex.Unlock()

		node.joinEtcd(boots)
	}
}

type etcdMember struct {
	host    int
	name    string
	healthy bool
	learner bool
}

func (w *world) members() []etcdMember {
	var members []etcdMember

	for _, node := range w.allNodes() {
		node.mutex.Lock()
		if node.member {
			members = append(members, etcdMember{
				host: node.host, name: node.hostname, healthy: node.up && node.healthy, learner: node.learner,
			})
		}
		node.mutex.Unlock()
	}

	return members
}

// servesOlderMinor reports whether an API server of the cluster is of an older minor version than the node.
func (w *world) servesOlderMinor(node *simulatedNode) bool {
	node.mutex.Lock()
	own := node.kubernetes
	node.mutex.Unlock()

	return slices.ContainsFunc(w.allNodes(), func(other *simulatedNode) bool {
		other.mutex.Lock()
		defer other.mutex.Unlock()

		return other.apiServer != "" && minorOf(other.apiServer) < minorOf(own)
	})
}

func minorOf(version string) uint64 {
	return semver.MustParse(strings.TrimPrefix(version, "v")).Minor
}

func (w *world) hasQuorum() bool {
	return w.hasQuorumWithout(nil)
}

// hasQuorumWithout reports whether etcd has its quorum when a node is down. A learner does not count.
func (w *world) hasQuorumWithout(node *simulatedNode) bool {
	voting, healthy := 0, 0

	for _, member := range w.members() {
		if member.learner {
			continue
		}

		voting++

		if member.healthy && (node == nil || member.host != node.host) {
			healthy++
		}
	}

	return healthy > voting/2
}

func (w *world) allNodesBut(node *simulatedNode) []*simulatedNode {
	return slices.DeleteFunc(slices.Clone(w.allNodes()), func(other *simulatedNode) bool { return other == node })
}

// connect opens a connection to a node. One that is down either refuses at once or does not answer at all.
func (w *world) connect(ctx context.Context, p *process, host int) (net.Conn, error) {
	node := w.nodeAt(host)

	reachable := node != nil && !w.isActive(faultNode+strconv.Itoa(host))
	if reachable {
		node.mutex.Lock()
		reachable = node.up
		listener := node.listener
		node.mutex.Unlock()

		if reachable {
			return listener.DialContext(ctx)
		}
	}

	if w.chance("dial "+p.name, 50) {
		return nil, errRefused
	}

	<-ctx.Done()

	return nil, ctx.Err()
}

// workload is the connection of a process to the API server of the cluster, which runs on its control plane nodes.
func (p *process) workload(request *http.Request) (*http.Response, error) {
	if !sleep(request.Context(), p.world.span("workload "+p.name, time.Millisecond, 20*time.Millisecond)) {
		return nil, request.Context().Err()
	}

	if p.dead.Load() || !p.world.hasQuorum() ||
		p.world.isActive(faultWorkload) && p.world.chance("workload fault", 60) {
		return nil, errRefused
	}

	return inProcess{handler: p.world.workloads}.RoundTrip(request)
}

// accessAs is a client that no fault concerns, for the parts of the world other than kommodity.
func (w *world) accessAs(actor string) ctrlclient.Client {
	client, err := ctrlclient.New(&rest.Config{
		Host: "http://" + actor, QPS: -1, UserAgent: actor, Transport: actorAccess{world: w, actor: actor},
		ContentType: "application/json",
	}, ctrlclient.Options{Scheme: simulationScheme(), Mapper: simulationMapper()})
	must(err)

	return client
}

type actorAccess struct {
	world *world
	actor string
}

func (t actorAccess) RoundTrip(request *http.Request) (*http.Response, error) {
	return inProcess{handler: t.world.api}.RoundTrip(
		request.WithContext(context.WithValue(request.Context(), actorKey{}, t.actor)))
}

// insist repeats a request of the user until kommodity takes it.
func (w *world) insist(what string, request func() error) {
	for attempt := 0; ; attempt++ {
		err := request()
		if err == nil || w.ctx.Err() != nil {
			return
		}

		if attempt > 0 && attempt%100 == 0 {
			w.logf("user: still trying to %s: %v", what, err)
		}

		if attempt == 1000 {
			w.failf("simulation", "the API server never took: %s: %v", what, err)

			return
		}

		sleep(w.ctx, 3*time.Second)
	}
}

func objectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Namespace: namespace, Name: name, Labels: map[string]string{clusterv1.ClusterNameLabel: simulatedCluster},
	}
}

func (w *world) create(client ctrlclient.Client, object ctrlclient.Object) {
	w.insist("create "+object.GetName(), func() error {
		object.SetResourceVersion("")

		return ctrlclient.IgnoreAlreadyExists(client.Create(w.ctx, object))
	})
}

func (w *world) mergeStatus(client ctrlclient.Client, object ctrlclient.Object, fields map[string]any) error {
	patch, err := json.Marshal(map[string]any{statusField: fields})
	must(err)

	return client.Status().Patch(w.ctx, object, ctrlclient.RawPatch("application/merge-patch+json", patch))
}

// createCluster is the first release of the Helm chart.
func (w *world) createCluster() {
	user := w.accessAs(actorUser)

	w.create(user, &corev1.Secret{ObjectMeta: objectMeta(simulatedCluster + "-talos"),
		Data: map[string][]byte{"bundle": w.authority.bundle}})

	kubeconfig, err := base64.StdEncoding.DecodeString(storedKubeconfig())
	must(err)
	w.create(user, &corev1.Secret{ObjectMeta: objectMeta(simulatedCluster + "-kubeconfig"),
		Type: clusterv1.ClusterSecretType, Data: map[string][]byte{"value": kubeconfig}})

	infra := &unstructured.Unstructured{Object: map[string]any{specField: map[string]any{
		"controlPlaneRegions":      []any{"fsn1"},
		"controlPlaneLoadBalancer": map[string]any{"enabled": false},
		"controlPlaneEndpoint":     map[string]any{"host": storedNet + "1", "port": int64(workloadPort)},
		"hetznerSecretRef":         map[string]any{nameField: "hetzner", "key": map[string]any{"hcloudToken": "hcloud"}},
		"sshKeys":                  map[string]any{},
	}}}
	infra.SetAPIVersion(infraVersion)
	infra.SetKind("HetznerCluster")
	infra.SetNamespace(namespace)
	infra.SetName(simulatedCluster)
	w.create(user, infra)
	w.insist("report the infrastructure", func() error { return w.mergeStatus(user, infra, map[string]any{"ready": true}) })

	w.create(user, &clusterv1.Cluster{
		ObjectMeta: objectMeta(simulatedCluster),
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: controlplanev1.GroupVersion.Group, Kind: "TalosControlPlane", Name: controlPlaneName,
			},
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infraGroup, Kind: "HetznerCluster", Name: simulatedCluster,
			},
		},
	})

	if w.plan.HealthCheck > 0 {
		timeout := int32(w.plan.HealthCheck) //nolint:gosec // Small.
		w.create(user, &clusterv1.MachineHealthCheck{
			ObjectMeta: objectMeta(simulatedCluster),
			Spec: clusterv1.MachineHealthCheckSpec{
				ClusterName: simulatedCluster,
				Selector:    metav1.LabelSelector{MatchLabels: map[string]string{clusterv1.ClusterNameLabel: simulatedCluster}},
				Checks: clusterv1.MachineHealthCheckChecks{UnhealthyNodeConditions: []clusterv1.UnhealthyNodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionFalse, TimeoutSeconds: &timeout},
					{Type: corev1.NodeReady, Status: corev1.ConditionUnknown, TimeoutSeconds: &timeout},
				}},
			},
		})
	}

	w.setRole(true, w.plan.Start)
	w.setRole(false, w.plan.Start)
}

func (r simulatedRelease) configuration(world string, role string) bootstrapv1.TalosConfigSpec {
	image := r.installerImage(world)
	patches := []string{"machine:\n  env:\n    LOG_LEVEL: warn\n"}

	if r.RebootKey != "" {
		patches = append(patches, "machine:\n  env:\n    "+rebootVariable+": \""+r.RebootKey+"\"\n")
	}

	if versionBelow(r.Talos, firstWithDocuments) {
		patches = append(patches, "machine:\n  install:\n    disk: /dev/sda\n    image: \""+image+"\"\n")
	} else {
		patches = append(patches, "apiVersion: v1alpha1\nkind: UnattendedInstallConfig\ninstaller:\n  image: \""+image+
			"\"\nprovisioning:\n  diskSelector:\n    match: system_disk\n  wipe: false\n")
	}

	return bootstrapv1.TalosConfigSpec{
		GenerateType: role, TalosVersion: r.Talos, StrategicPatches: patches,
		Hostname: bootstrapv1.HostnameSpec{Source: "InfrastructureName"},
	}
}

func (w *world) serverTemplate(user ctrlclient.Client, role string, wanted simulatedRelease) clusterv1.ContractVersionedObjectReference {
	size := wanted.ServerType
	if size == "" {
		size = serverType
	}

	reference := strings.ToLower(strings.Join([]string{simulatedCluster, role, wanted.Talos, size}, "-"))
	template := &unstructured.Unstructured{Object: map[string]any{specField: map[string]any{
		"template": map[string]any{specField: map[string]any{
			typeField: size, imageNameField: "talos-" + wanted.Talos,
			"publicNetwork": map[string]any{"enableIPv4": true, "enableIPv6": true},
		}},
	}}}
	template.SetAPIVersion(infraVersion)
	template.SetKind(kindHCloudMachine + "Template")
	template.SetNamespace(namespace)
	template.SetName(reference)
	w.create(user, template)

	return clusterv1.ContractVersionedObjectReference{APIGroup: infraGroup, Kind: template.GetKind(), Name: reference}
}

func (w *world) annotations(inPlace bool) map[string]string {
	if !inPlace {
		return nil
	}

	return map[string]string{inplace.UpgradeStrategyAnnotation: inplace.UpgradeStrategyInPlace}
}

// setRole is what a Helm upgrade does to the control plane or the pool.
func (w *world) setRole(controlPlane bool, wanted simulatedRelease) {
	user := w.accessAs(actorUser)

	w.mutex.Lock()
	w.wanted[controlPlane] = wanted
	w.history[controlPlane] = append(w.history[controlPlane], wanted)
	w.templates++
	number := w.templates
	w.mutex.Unlock()

	if controlPlane {
		w.logf("user: control plane wants %s", wanted)
		w.setControlPlane(user, wanted)
	} else {
		w.logf("user: pool wants %s", wanted)
		w.setPool(user, wanted, number)
	}
}

func (w *world) change(user ctrlclient.Client, object ctrlclient.Object, mutate func()) {
	w.insist("change "+object.GetName(), func() error {
		err := user.Get(w.ctx, ctrlclient.ObjectKeyFromObject(object), object)
		if apierrors.IsNotFound(err) {
			mutate()

			return user.Create(w.ctx, object)
		}

		if err != nil {
			return err
		}

		original, _ := object.DeepCopyObject().(ctrlclient.Object)

		mutate()

		return user.Patch(w.ctx, object, ctrlclient.MergeFrom(original))
	})
}

func (w *world) setControlPlane(user ctrlclient.Client, wanted simulatedRelease) {
	reference := w.serverTemplate(user, "control-plane", wanted)
	controlPlane := &controlplanev1.TalosControlPlane{ObjectMeta: objectMeta(controlPlaneName)}
	replicas, surge := int32(w.plan.ControlPlanes), intstr.FromInt32(1) //nolint:gosec // Small.

	w.change(user, controlPlane, func() {
		controlPlane.Annotations = w.annotations(w.plan.InPlace.of(true))
		controlPlane.Spec.Replicas = &replicas
		controlPlane.Spec.RolloutStrategy = &controlplanev1.RolloutStrategy{
			Type: controlplanev1.RollingUpdateStrategyType, RollingUpdate: &controlplanev1.RollingUpdate{MaxSurge: &surge},
		}

		if w.onDelete(true) {
			controlPlane.Spec.RolloutStrategy = &controlplanev1.RolloutStrategy{Type: controlplanev1.OnDeleteStrategyType}
		}

		controlPlane.Spec.Version = wanted.Kubernetes
		controlPlane.Spec.MachineTemplate.Spec.InfrastructureRef = reference
		controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig = wanted.configuration(w.id, "controlplane")
	})
}

func (w *world) setPool(user ctrlclient.Client, wanted simulatedRelease, number int) {
	reference := w.serverTemplate(user, "worker", wanted)
	template := fmt.Sprintf("%s-worker-%d", simulatedCluster, number)
	w.create(user, &bootstrapv1.TalosConfigTemplate{
		ObjectMeta: objectMeta(template),
		Spec: bootstrapv1.TalosConfigTemplateSpec{Template: bootstrapv1.TalosConfigTemplateResource{
			Spec: wanted.configuration(w.id, "worker"),
		}},
	})

	labels := map[string]string{clusterv1.ClusterNameLabel: simulatedCluster, clusterv1.MachineDeploymentNameLabel: poolName}
	replicas, zero, one := int32(w.plan.Workers), intstr.FromInt32(0), intstr.FromInt32(1) //nolint:gosec // Small.
	deployment := &clusterv1.MachineDeployment{ObjectMeta: objectMeta(poolName)}

	w.change(user, deployment, func() {
		revision := deployment.Annotations[clusterv1.RevisionAnnotation]
		deployment.Annotations = w.annotations(w.plan.InPlace.of(false))

		if revision != "" {
			if deployment.Annotations == nil {
				deployment.Annotations = map[string]string{}
			}

			deployment.Annotations[clusterv1.RevisionAnnotation] = revision
		}

		deployment.Spec.ClusterName = simulatedCluster
		deployment.Spec.Replicas = &replicas
		deployment.Spec.Selector = metav1.LabelSelector{MatchLabels: labels}
		deployment.Spec.Rollout.Strategy.Type = clusterv1.RollingUpdateMachineDeploymentStrategyType
		deployment.Spec.Rollout.Strategy.RollingUpdate.MaxSurge = &zero
		deployment.Spec.Rollout.Strategy.RollingUpdate.MaxUnavailable = &one

		if w.onDelete(false) {
			deployment.Spec.Rollout.Strategy = clusterv1.MachineDeploymentRolloutStrategy{
				Type: clusterv1.OnDeleteMachineDeploymentStrategyType,
			}
		}

		deployment.Spec.Template.Labels = labels
		deployment.Spec.Template.Spec = clusterv1.MachineSpec{
			ClusterName: simulatedCluster, Version: wanted.Kubernetes, InfrastructureRef: reference,
			Bootstrap: clusterv1.Bootstrap{ConfigRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: bootstrapGroup, Kind: "TalosConfigTemplate", Name: template,
			}},
		}
	})
}

func (w *world) onDelete(controlPlane bool) bool {
	return w.plan.OnDelete.of(controlPlane) && !w.isActive(changeStrategy)
}

func (w *world) machines(client ctrlclient.Client) []clusterv1.Machine {
	machines := &clusterv1.MachineList{}
	_ = client.List(w.ctx, machines, ctrlclient.InNamespace(namespace))

	return machines.Items
}

// runCloud plays the infrastructure provider and the servers: a new HCloudMachine gets a server that boots the image of
// its template with the bootstrap data of its Machine, and a deleted one loses it.
func (w *world) runCloud() {
	cloud := w.accessAs(actorCloud)
	starting := map[string]bool{}

	for sleep(w.ctx, tick) {
		w.api.collectGarbage()

		servers := &unstructured.UnstructuredList{}
		servers.SetAPIVersion(infraVersion)
		servers.SetKind(kindHCloudMachine + "List")

		if cloud.List(w.ctx, servers) != nil {
			continue
		}

		machines := w.machines(cloud)

		for index := range servers.Items {
			server := &servers.Items[index]

			if !server.GetDeletionTimestamp().IsZero() {
				w.removeServer(cloud, server)

				continue
			}

			position := slices.IndexFunc(machines, func(machine clusterv1.Machine) bool {
				return machine.Spec.InfrastructureRef.Name == server.GetName() && machine.Spec.Bootstrap.DataSecretName != nil
			})
			if starting[server.GetName()] || position < 0 {
				continue
			}

			starting[server.GetName()] = true

			w.spawn(func() { w.startServer(cloud, server, &machines[position]) })
		}
	}
}

const serverFinalizer = "simulation/server"

func (w *world) startServer(cloud ctrlclient.Client, server *unstructured.Unstructured, machine *clusterv1.Machine) {
	secret := &corev1.Secret{}

	w.insist("read the bootstrap data", func() error {
		return cloud.Get(w.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: *machine.Spec.Bootstrap.DataSecretName}, secret)
	})

	if !w.pause("server", 10*time.Second, 40*time.Second) {
		return
	}

	read, err := readConfiguration(secret.Data["value"])
	if err != nil {
		w.failf("simulation", "server %s: %v", server.GetName(), err)

		return
	}

	image, _, _ := unstructured.NestedString(server.Object, specField, imageNameField)

	w.mutex.Lock()
	host := len(w.nodes) + 2
	node := &simulatedNode{
		world: w, host: host, server: server.GetName(), hostname: server.GetName(),
		providerID: fmt.Sprintf("hcloud://%d", 1000+host), controlPlane: util.IsControlPlaneMachine(machine),
		schematic: testSchematic, talos: strings.TrimPrefix(image, "talos-"), configured: read.kubernetes,
		rebootKey: read.rebootKey,
	}
	w.nodes = append(w.nodes, node)
	w.mutex.Unlock()

	if host > maxHosts {
		w.failf("replaced", "%d servers were created", host)

		return
	}

	w.logf("cloud: server %s (%d) boots %s", node.server, host, node.talos)
	node.boot()

	patch := []byte(`{"metadata":{"finalizers":["` + serverFinalizer + `"]},"spec":{"providerID":"` + node.providerID + `"}}`)

	w.insist("report a server", func() error {
		return cloud.Patch(w.ctx, server, ctrlclient.RawPatch("application/merge-patch+json", patch))
	})
	w.insist("report a server", func() error {
		return w.mergeStatus(cloud, server, map[string]any{
			"ready": true, "addresses": []any{map[string]any{typeField: "InternalIP", "address": storedNet + strconv.Itoa(host)}},
			"conditions": []any{map[string]any{
				typeField: "Ready", statusField: "True", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
			}},
		})
	})
}

func (w *world) removeServer(cloud ctrlclient.Client, server *unstructured.Unstructured) {
	for _, node := range w.allNodes() {
		if node.server != server.GetName() {
			continue
		}

		node.mutex.Lock()
		was := node.gone
		node.gone, node.member = true, false
		node.mutex.Unlock()

		if !was {
			node.shutDown()
			w.happened(nodeAction{node: node, what: actionDeleted})
		}
	}

	if len(server.GetFinalizers()) > 0 {
		_ = cloud.Patch(w.ctx, server, ctrlclient.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`)))
	}
}

// settled reports whether the cluster is what the user wants and nothing is left to do.
func (w *world) settled(client ctrlclient.Client) (bool, string) {
	machines := w.machines(client)

	w.mutex.Lock()
	wanted := map[bool]simulatedRelease{true: w.wanted[true], false: w.wanted[false]}
	w.mutex.Unlock()

	if len(machines) != w.plan.ControlPlanes+w.plan.Workers {
		return false, fmt.Sprintf("%d machines", len(machines))
	}

	for index := range machines {
		machine := &machines[index]
		release := wanted[util.IsControlPlaneMachine(machine)]
		node := w.nodeOfMachine(machine)

		if node == nil || !node.runs(release) || machine.Spec.Version != release.Kubernetes {
			return false, machine.Name + " does not run the release"
		}

		if !w.quiet(machine) {
			return false, machine.Name + " is not quiet"
		}
	}

	controlPlane, deployment := w.controlPlane(client), w.deployment(client)

	switch {
	case conditions.IsFalse(controlPlane, string(controlplanev1.MachinesSpecUpToDateCondition)),
		controlPlane.Status.ObservedGeneration != controlPlane.Generation:
		return false, "the control plane has work to do"
	case w.plan.Workers > 0 && !conditions.IsFalse(deployment, clusterv1.MachineDeploymentRollingOutCondition),
		deployment.Status.ObservedGeneration != deployment.Generation:
		return false, "the pool has work to do"
	default:
		return true, ""
	}
}

func (w *world) controlPlane(client ctrlclient.Client) *controlplanev1.TalosControlPlane {
	controlPlane := &controlplanev1.TalosControlPlane{}
	_ = client.Get(w.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: controlPlaneName}, controlPlane)

	return controlPlane
}

func (w *world) deployment(client ctrlclient.Client) *clusterv1.MachineDeployment {
	deployment := &clusterv1.MachineDeployment{}
	_ = client.Get(w.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: poolName}, deployment)

	return deployment
}

// quiet is the helper of the contract test without the skip-remediation annotation, which has an invariant of its own.
func (w *world) quiet(machine *clusterv1.Machine) bool {
	machine = machine.DeepCopy()
	delete(machine.Annotations, skipRemediation)

	return quiet(machine)
}

func (w *world) nodeOfMachine(machine *clusterv1.Machine) *simulatedNode {
	for _, node := range w.allNodes() {
		if node.server == machine.Spec.InfrastructureRef.Name {
			return node
		}
	}

	return nil
}

func (n *simulatedNode) runs(release simulatedRelease) bool {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	return n.up && n.ready && n.talos == release.Talos && n.kubernetes == release.Kubernetes
}

func pushSimulatedImage(backend http.Handler, repository string, version string, image v1.Image) string {
	reference := "images" + registryDomain + "/" + repository + ":" + version

	tag, err := name.NewTag(reference)
	must(err)
	must(remote.Write(tag, image, remote.WithTransport(inProcess{handler: backend})))

	digest, err := image.Digest()
	must(err)

	return digest.String()
}

func newSimulationBackend() http.Handler {
	return registry.New(registry.Logger(log.New(io.Discard, "", 0)))
}

// newAuthority makes the secrets of a cluster, which takes too long to do for every simulation.
func newAuthority() simulationAuthority {
	contract, err := talosconfigcontract.ParseContractFromVersion("v1.12")
	must(err)

	generated, err := secrets.NewBundle(secrets.NewClock(), contract)
	must(err)

	encoded, err := yaml.Marshal(generated)
	must(err)

	return simulationAuthority{bundle: encoded, created: time.Now()}
}
