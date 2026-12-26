package inplace

import (
	"context"
	"fmt"

	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// checkOrder makes workers wait for the control plane. No worker may run a newer Talos or kubelet than any control
// plane node, and a control plane with a change under way comes first.
//
// Objects of one release are written one after the other, usually the MachineDeployment first. So a worker target
// that is newer than the target of the control plane is a wait and not a refusal: the control plane may get its new
// target within the second, and Cluster API would keep a refusal for 5 minutes.
//
// All of it is read without the cache: a change of the control plane may be a moment old.
func (c *Client) checkOrder(ctx context.Context, clusterKey types.NamespacedName, wanted Versions) error {
	controlPlane, err := c.controlPlaneOf(ctx, clusterKey)
	if err != nil {
		return err
	}

	err = checkControlPlaneTarget(controlPlane, wanted)
	if err != nil {
		return err
	}

	onDelete := controlPlane.Spec.RolloutStrategy != nil &&
		controlPlane.Spec.RolloutStrategy.Type == controlplanev1.OnDeleteStrategyType

	err = checkControlPlaneRollout(controlPlane, onDelete)
	if err != nil {
		return err
	}

	machines := &clusterv1.MachineList{}

	err = c.apiReader.List(ctx, machines, ctrlclient.InNamespace(clusterKey.Namespace), ctrlclient.MatchingLabels{
		clusterv1.ClusterNameLabel:         clusterKey.Name,
		clusterv1.MachineControlPlaneLabel: "",
	})
	if err != nil {
		return fmt.Errorf("failed to list control plane machines of %s: %w", clusterKey, err)
	}

	if len(machines.Items) != int(ptr.Deref(controlPlane.Spec.Replicas, 1)) {
		return wait("waiting for the control plane, which has %d of %d machines",
			len(machines.Items), ptr.Deref(controlPlane.Spec.Replicas, 1))
	}

	for i := range machines.Items {
		err = checkControlPlaneNode(&machines.Items[i], wanted, onDelete)
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *Client) controlPlaneOf(
	ctx context.Context,
	clusterKey types.NamespacedName,
) (*controlplanev1.TalosControlPlane, error) {
	cluster := &clusterv1.Cluster{}

	err := c.apiReader.Get(ctx, clusterKey, cluster)
	if err != nil {
		return nil, fmt.Errorf("failed to read cluster %s: %w", clusterKey, err)
	}

	reference := cluster.Spec.ControlPlaneRef
	if reference.Kind != kindTalosControlPlane {
		return nil, refuse(ErrControlPlaneKind,
			"in-place upgrades need a control plane of kind %s, but cluster %s has %q",
			kindTalosControlPlane, clusterKey.Name, reference.Kind)
	}

	controlPlane := &controlplanev1.TalosControlPlane{}
	key := types.NamespacedName{Namespace: clusterKey.Namespace, Name: reference.Name}

	err = c.apiReader.Get(ctx, key, controlPlane)
	if err != nil {
		return nil, fmt.Errorf("failed to read control plane %s: %w", key, err)
	}

	return controlPlane, nil
}

// checkControlPlaneTarget compares the target of a pool with that of the control plane. A control plane that is
// replaced may name no installer. Its nodes are compared all the same.
func checkControlPlaneTarget(controlPlane *controlplanev1.TalosControlPlane, wanted Versions) error {
	config := controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig

	talos := versionOfImage(installerImageOf(config))
	if talos == "" {
		talos, _ = talosVersionOf(config.TalosVersion)
	}

	for _, pair := range []struct{ component, controlPlane, worker string }{
		{component: "Talos", controlPlane: talos, worker: wanted.Talos},
		{component: "Kubernetes", controlPlane: controlPlane.Spec.Version, worker: wanted.Kubernetes},
	} {
		older, err := olderThan(pair.controlPlane, pair.worker)
		if err != nil || !older {
			continue
		}

		return wait("this pool wants %s %s but the control plane is set to %s: "+
			"workers never run a newer version than the control plane, so set the control plane to %s first",
			pair.component, pair.worker, pair.controlPlane, pair.worker)
	}

	return nil
}

// checkControlPlaneRollout waits for a rollout that is under way. With OnDelete, outdated machines stay as they are for
// good, and the versions of the nodes decide. They may have been upgraded by hand.
func checkControlPlaneRollout(controlPlane *controlplanev1.TalosControlPlane, onDelete bool) error {
	if controlPlane.Status.ObservedGeneration != controlPlane.Generation {
		return wait("waiting for the control plane, which has a change that is not processed yet")
	}

	if !onDelete && conditions.IsFalse(controlPlane, string(controlplanev1.MachinesSpecUpToDateCondition)) {
		return wait("waiting for the control plane to finish its rollout: %s",
			conditions.GetMessage(controlPlane, string(controlplanev1.MachinesSpecUpToDateCondition)))
	}

	return nil
}

func checkControlPlaneNode(machine *clusterv1.Machine, wanted Versions, onDelete bool) error {
	if !machine.DeletionTimestamp.IsZero() {
		return wait("waiting for the control plane: Machine %s is being deleted", machine.Name)
	}

	if updatingInPlace(machine) {
		return wait("waiting for the control plane: Machine %s is being updated in place", machine.Name)
	}

	running, err := nodeOf(machine)
	if err != nil {
		return err
	}

	for _, pair := range []struct{ component, running, wanted string }{
		{component: "Talos", running: running.versions.Talos, wanted: wanted.Talos},
		{component: "kubelet", running: running.versions.Kubernetes, wanted: wanted.Kubernetes},
	} {
		older, err := olderThan(pair.running, pair.wanted)
		if err != nil {
			return refuse(ErrInvalidVersion, "Machine %s reports %s %q, which cannot be compared with %s",
				machine.Name, pair.component, pair.running, pair.wanted)
		}

		if older && onDelete {
			return wait("the control plane does not update Machine %s, which runs %s %s while this pool wants %s: "+
				"its rollout strategy type is %s, set it to %s",
				machine.Name, pair.component, pair.running, pair.wanted,
				controlplanev1.OnDeleteStrategyType, controlplanev1.RollingUpdateStrategyType)
		}

		if older {
			return wait("waiting for the control plane: Machine %s runs %s %s and this pool wants %s",
				machine.Name, pair.component, pair.running, pair.wanted)
		}
	}

	if !conditions.IsTrue(machine, clusterv1.MachineNodeHealthyCondition) {
		return wait("waiting for the control plane: the Node of Machine %s is not healthy", machine.Name)
	}

	return nil
}

func olderThan(version string, other string) (bool, error) {
	left, err := parseVersion(version)
	if err != nil {
		return false, err
	}

	right, err := parseVersion(other)
	if err != nil {
		return false, err
	}

	return left.LT(right), nil
}
