package inplace

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	"sigs.k8s.io/cluster-api/core/reconcilers/machinedeployment/mdutil"
	"sigs.k8s.io/cluster-api/pkg/runtimesdk/hooks"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// waitSeconds is how long Cluster API waits before it asks again about something that is not decided yet.
const waitSeconds = 30

// osImageVersion finds the version in the OS image of a Talos node, such as "Talos (v1.14.9)".
var osImageVersion = regexp.MustCompile(`^Talos \((.+)\)$`)

// waitError reports an update that cannot start yet for a reason that lies elsewhere and is expected to pass.
type waitError struct {
	message string
}

func (e *waitError) Error() string {
	return e.message
}

func wait(format string, args ...any) error {
	return &waitError{message: fmt.Sprintf(format, args...)}
}

// firstWait keeps the first wait and drops later ones, while other errors end the checks. A refusal is worth more to
// the user than a wait, because the wait would only end in the refusal.
type firstWait struct {
	err error
}

func (w *firstWait) keep(err error) error {
	_, isWait := errors.AsType[*waitError](err)
	if !isWait {
		return err
	}

	if w.err == nil {
		w.err = err
	}

	return nil
}

// checkControlPlaneMachine decides about one control plane machine. The control plane provider already offers one at a
// time, and only while etcd and the other nodes are healthy.
func (c *Client) checkControlPlaneMachine(
	ctx context.Context,
	change change,
	owner owner,
	machine *clusterv1.Machine,
) error {
	wanted, err := checkChange(change, owner)
	if err != nil {
		return err
	}

	return c.checkMachine(ctx, change, owner, wanted, machine)
}

// checkPool decides about all machines of an old MachineSet at once, because Cluster API applies the answer to each.
func (c *Client) checkPool(
	ctx context.Context,
	change change,
	owner owner,
	machineSet *clusterv1.MachineSet,
) error {
	wanted, err := checkChange(change, owner)
	if err != nil {
		return err
	}

	machines, err := c.machinesOf(ctx, machineSet)
	if err != nil {
		return err
	}

	if len(machines) == 0 {
		return nil
	}

	err = checkRollout(owner.deployment)
	if err != nil {
		return err
	}

	pending := firstWait{}

	err = pending.keep(c.checkOrder(ctx, clusterOf(machineSet.Namespace, machineSet.Spec.ClusterName), wanted.versions))
	if err != nil {
		return err
	}

	for i := range machines {
		err = pending.keep(c.checkMachine(ctx, change, owner, wanted, &machines[i]))
		if err != nil {
			return err
		}
	}

	return pending.err
}

// checkChange holds the checks that need no machine.
func checkChange(change change, owner owner) (target, error) {
	err := owner.checkStrategy()
	if err != nil {
		return target{}, err
	}

	_, err = ExpectedPlatform(change.infrastructureKind)
	if err != nil {
		return target{}, err
	}

	err = change.checkSplit()
	if err != nil {
		return target{}, err
	}

	return targetOf(change.wantedConfig, change.kubernetes)
}

// checkRollout refuses a rollout that creates machines or takes down more than one at a time.
func checkRollout(deployment *clusterv1.MachineDeployment) error {
	if deployment == nil || deployment.Spec.Replicas == nil || *deployment.Spec.Replicas == 0 {
		return nil
	}

	surge, unavailable := mdutil.MaxSurge(*deployment), mdutil.MaxUnavailable(*deployment)
	if surge == 0 && unavailable == 1 {
		return nil
	}

	return refuse(ErrRolloutStrategy,
		"the rolling update allows %d extra and %d unavailable machines: set maxSurge to 0 and maxUnavailable to 1, "+
			"so that no machine is created and one is updated at a time", surge, unavailable)
}

func (c *Client) machinesOf(ctx context.Context, machineSet *clusterv1.MachineSet) ([]clusterv1.Machine, error) {
	list := &clusterv1.MachineList{}

	err := c.client.List(ctx, list, ctrlclient.InNamespace(machineSet.Namespace),
		ctrlclient.MatchingLabels{clusterv1.ClusterNameLabel: machineSet.Spec.ClusterName})
	if err != nil {
		return nil, fmt.Errorf("failed to list machines of %s: %w", machineSet.Name, err)
	}

	machines := make([]clusterv1.Machine, 0, len(list.Items))

	for _, machine := range list.Items {
		if metav1.IsControlledBy(&machine, machineSet) && machine.DeletionTimestamp.IsZero() {
			machines = append(machines, machine)
		}
	}

	return machines, nil
}

// checkMachine decides whether one machine can be brought to the target. Versions are those the node reports, because
// the spec of a machine in a stuck update already names the target of that update.
func (c *Client) checkMachine(
	ctx context.Context,
	change change,
	owner owner,
	wanted target,
	machine *clusterv1.Machine,
) error {
	node, err := nodeOf(machine)
	if err != nil {
		return err
	}

	pending := firstWait{}
	_ = pending.keep(checkHealth(machine))

	plan, err := CheckVersions(node.versions, wanted.versions)
	if err != nil {
		return about(machine, err)
	}

	if !plan.UpgradeTalos {
		err = c.checkSameTalos(ctx, change, wanted, node)
	} else {
		_, err = c.preflight(ctx, owner, wanted.installer, node)
	}

	err = pending.keep(about(machine, err))
	if err != nil {
		return err
	}

	return pending.err
}

// checkSameTalos checks the installer for a node that already runs the target version.
func (c *Client) checkSameTalos(ctx context.Context, change change, wanted target, node node) error {
	currentImage := installerImageOf(change.currentConfig)

	err := CheckInstallerChange(currentImage, wanted.installer, node.versions.Talos, RunningSchematic{})
	if err == nil || wanted.installer.Schematic == "" {
		return err
	}

	// The node may have been upgraded by hand to the wanted schematic.
	running, err := c.runningSchematic(ctx, node)
	if err != nil {
		return err
	}

	return CheckInstallerChange(currentImage, wanted.installer, node.versions.Talos, running)
}

// preflight checks the installer for a node that will run it, and returns the reference to install.
func (c *Client) preflight(
	ctx context.Context,
	owner owner,
	installer InstallerReference,
	node node,
) (string, error) {
	running := RunningSchematic{}

	if !owner.allowsSchematicChange() {
		var err error

		running, err = c.runningSchematic(ctx, node)
		if err != nil {
			return "", err
		}
	}

	result, err := c.inspector.Preflight(ctx, PreflightRequest{
		InfrastructureKind:   node.infrastructureKind,
		Architecture:         node.architecture,
		InstallerImage:       installer.String(),
		TargetTalos:          installer.TalosVersion(),
		Schematic:            running,
		AllowSchematicChange: owner.allowsSchematicChange(),
	})
	if errors.Is(err, ErrInstallerPending) || errors.Is(err, ErrInstallerUnavailable) {
		return "", wait("%v", err)
	}

	return result.PinnedReference, err
}

// about names the machine in a refusal or wait.
func about(machine *clusterv1.Machine, err error) error {
	refused, isRefused := errors.AsType[*RefusedError](err)
	waiting, isWaiting := errors.AsType[*waitError](err)

	switch {
	case isRefused:
		return &RefusedError{Reason: refused.Reason, Message: "Machine " + machine.Name + ": " + refused.Message}
	case isWaiting:
		return wait("Machine %s: %s", machine.Name, waiting.message)
	default:
		return err
	}
}

// node is what a machine runs, from the status Cluster API copies from the Node.
type node struct {
	machineUID         types.UID
	bootID             string
	cluster            types.NamespacedName
	infrastructureKind string
	architecture       string
	versions           Versions
	addresses          []string
}

func nodeOf(machine *clusterv1.Machine) (node, error) {
	info := machine.Status.NodeInfo
	if !machine.Status.NodeRef.IsDefined() || info == nil {
		return node{}, wait("Machine %s has no Node yet, so what it runs is not known: wait until it has joined the cluster",
			machine.Name)
	}

	match := osImageVersion.FindStringSubmatch(info.OSImage)
	if match == nil {
		return node{}, refuse(ErrInvalidVersion, "Machine %s runs %q, which is not Talos", machine.Name, info.OSImage)
	}

	version, valid := talosVersionOf(match[1])
	if !valid {
		return node{}, refuse(ErrInvalidVersion, "Machine %s runs Talos %q, which is not a release version",
			machine.Name, match[1])
	}

	addresses := make([]string, 0, len(machine.Status.Addresses))

	for _, address := range machine.Status.Addresses {
		if address.Type == clusterv1.MachineInternalIP || address.Type == clusterv1.MachineExternalIP {
			addresses = append(addresses, address.Address)
		}
	}

	return node{
		machineUID:         machine.UID,
		bootID:             info.BootID,
		cluster:            clusterOf(machine.Namespace, machine.Spec.ClusterName),
		infrastructureKind: machine.Spec.InfrastructureRef.Kind,
		architecture:       info.Architecture,
		versions:           Versions{Talos: version, Kubernetes: info.KubeletVersion},
		addresses:          addresses,
	}, nil
}

func clusterOf(namespace string, name string) types.NamespacedName {
	return types.NamespacedName{Namespace: namespace, Name: name}
}

// checkHealth waits while a machine is not in a state to start from. An update that is stuck, or was given up because
// its target was wrong, may be what made the node unhealthy, so correcting the target must not wait for it.
func checkHealth(machine *clusterv1.Machine) error {
	_, abandoned := machine.Annotations[clusterv1.UpdateDirtyAnnotation]

	if updatingInPlace(machine) {
		if !updateStuck(machine) {
			return wait("Machine %s is still being updated in place", machine.Name)
		}

		abandoned = true
	}

	if abandoned || conditions.IsTrue(machine, clusterv1.MachineNodeHealthyCondition) {
		return nil
	}

	message := conditions.GetMessage(machine, clusterv1.MachineNodeHealthyCondition)
	if message == "" {
		message = "its Node has not reported that it is Ready"
	}

	return wait("Machine %s is not healthy and no update starts on it: %s", machine.Name, strings.TrimSpace(message))
}

// updatingInPlace reports an update that Cluster API started or has not cleaned up yet.
func updatingInPlace(machine *clusterv1.Machine) bool {
	_, marked := machine.Annotations[clusterv1.UpdateInProgressAnnotation]

	return marked || hooks.IsPending(runtimehooksv1.UpdateMachine, machine)
}

func updateStuck(machine *clusterv1.Machine) bool {
	reason := conditions.GetReason(machine, clusterv1.MachineUpdatingCondition)

	return conditions.IsTrue(machine, clusterv1.MachineUpdatingCondition) &&
		(reason == clusterv1.MachineInPlaceUpdateFailedReason || reason == clusterv1.MachineInPlaceUpdateBlockedReason)
}
