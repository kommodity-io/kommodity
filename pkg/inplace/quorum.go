package inplace

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/zapr"
	"github.com/kommodity-io/kommodity/pkg/logging"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"github.com/siderolabs/cluster-api-control-plane-provider-talos/controllers"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// checkQuorum waits while the node of a control plane machine cannot go down without costing etcd its quorum. The
// control plane provider checks this before an update begins, but the install and the drain take minutes, and a user or
// a health check can delete another machine in that time.
//
// A node whose own etcd is down costs nothing more when it goes down. It never waits: a new version may be what repairs
// it.
func (c *Client) checkQuorum(ctx context.Context, machine *clusterv1.Machine) error {
	if !util.IsControlPlaneMachine(machine) {
		return nil
	}

	clusterKey := clusterOf(machine.Namespace, machine.Spec.ClusterName)

	controlPlane, err := c.controlPlaneOf(ctx, clusterKey)
	if err != nil {
		return err
	}

	machines, err := c.controlPlaneMachines(ctx, clusterKey)
	if err != nil {
		return err
	}

	replicas := int(ptr.Deref(controlPlane.Spec.Replicas, 1))
	if replicas == 1 && len(machines) == 1 {
		return nil
	}

	members := c.etcd(ctx, controlPlane, machines)
	if members[machine.Name] == controllers.EtcdMemberDown {
		return nil
	}

	if len(machines) < replicas {
		return wait("waiting for the control plane, which has %d of %d machines, before the node goes down",
			len(machines), replicas)
	}

	return checkVotes(machines, members, machine.Name)
}

// checkVotes waits until all control plane machines but one are there to stay and their etcd members vote.
func checkVotes(machines []clusterv1.Machine, members map[string]controllers.EtcdMemberState, except string) error {
	for i := range machines {
		if machines[i].Name == except {
			continue
		}

		err := checkVote(&machines[i], members[machines[i].Name])
		if err != nil {
			return err
		}
	}

	return nil
}

func checkVote(other *clusterv1.Machine, member controllers.EtcdMemberState) error {
	switch {
	case !other.DeletionTimestamp.IsZero():
		return wait("waiting until Machine %s is deleted and replaced, before the node goes down", other.Name)
	case !conditions.IsTrue(other, clusterv1.MachineNodeHealthyCondition):
		return wait("waiting until the Node of Machine %s is healthy, before the node goes down", other.Name)
	case member == controllers.EtcdMemberVoting:
		return nil
	case member == controllers.EtcdMemberLearner:
		return wait("waiting until the new etcd member of Machine %s votes, before the node goes down", other.Name)
	case member == controllers.EtcdMemberDown:
		return wait("waiting until etcd on Machine %s is healthy, before the node goes down", other.Name)
	default:
		return wait("waiting until Machine %s says whether its etcd member is healthy, before the node goes down",
			other.Name)
	}
}

func (c *Client) controlPlaneMachines(
	ctx context.Context,
	clusterKey types.NamespacedName,
) ([]clusterv1.Machine, error) {
	machines := &clusterv1.MachineList{}

	// Without the cache: what counts is a machine that was deleted a moment ago.
	err := c.apiReader.List(ctx, machines, ctrlclient.InNamespace(clusterKey.Namespace), ctrlclient.MatchingLabels{
		clusterv1.ClusterNameLabel:         clusterKey.Name,
		clusterv1.MachineControlPlaneLabel: "",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list control plane machines of %s: %w", clusterKey, err)
	}

	return machines.Items, nil
}

// awaitQuorum holds back the reboot of a control plane node until etcd can do without it, for as long as the upgrade
// may take. The status of the Machine says what for.
func (c *Client) awaitQuorum(ctx context.Context, key types.NamespacedName) error {
	defer c.holds.Delete(key)

	for {
		err := c.checkReboot(ctx, key)

		waiting, isWaiting := errors.AsType[*waitError](err)
		if !isWaiting {
			return err
		}

		_, known := c.holds.Swap(key, waiting.message)
		if !known {
			logging.FromContext(ctx).Info("Holding back the reboot of a control plane node",
				zap.String("machine", key.String()), zap.String("reason", waiting.message))
		}

		select {
		case <-ctx.Done():
			return waiting
		case <-time.After(waitSeconds * time.Second):
		}
	}
}

func (c *Client) checkReboot(ctx context.Context, key types.NamespacedName) error {
	machine := &clusterv1.Machine{}

	err := c.apiReader.Get(ctx, key, machine)
	if err != nil {
		return fmt.Errorf("failed to read machine %s: %w", key, err)
	}

	return c.checkQuorum(ctx, machine)
}

func newEtcdReader(client ctrlclient.Client) EtcdReader {
	return func(
		ctx context.Context,
		controlPlane *controlplanev1.TalosControlPlane,
		machines []clusterv1.Machine,
	) map[string]controllers.EtcdMemberState {
		return controllers.EtcdMemberStates(ctx, client, zapr.NewLogger(logging.FromContext(ctx)), controlPlane, machines)
	}
}
