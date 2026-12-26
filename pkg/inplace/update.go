package inplace

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/siderolabs/cluster-api-bootstrap-provider-talos/pkg/inplace"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	"sigs.k8s.io/cluster-api/core/reconcilers/machinedeployment/mdutil"
	"sigs.k8s.io/cluster-api/util"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// StartedAnnotation is on a Machine from the start of the work on its node until the update has ended.
	StartedAnnotation = "kommodity.io/in-place-upgrade-started"

	// skipRemediationValue marks a skip-remediation annotation as ours. Cluster API ignores the value. One that a user
	// set has another value, and is never overwritten or removed.
	skipRemediationValue = "kommodity.io/in-place-upgrade"
)

// updateMachine does the next step of an update. Until the first step on the node, a worker still waits for its turn:
// Cluster API keeps the permission from canUpdateMachineSet for 5 minutes, and the control plane may have got a new
// target since.
func (c *Client) updateMachine(
	ctx context.Context,
	request *runtimehooksv1.UpdateMachineRequest,
	response *runtimehooksv1.UpdateMachineResponse,
) error {
	machine := &clusterv1.Machine{}

	err := c.client.Get(ctx, ctrlclient.ObjectKeyFromObject(&request.Desired.Machine), machine)
	if err != nil {
		return fmt.Errorf("failed to read machine %s: %w", request.Desired.Machine.Name, err)
	}

	_, err = ExpectedPlatform(machine.Spec.InfrastructureRef.Kind)
	if err != nil {
		respond(response, runtimehooksv1.MachineUpdateStatusBlocked, err.Error())

		return nil
	}

	_, started := machine.Annotations[StartedAnnotation]
	if !started {
		ready, err := c.beforeStart(ctx, machine, request, response)
		if err != nil || !ready {
			return err
		}
	}

	c.handler.DoUpdateMachine(ctx, request, response)

	reason, held := c.holds.Load(ctrlclient.ObjectKeyFromObject(machine))
	if held && response.UpdateStatus != runtimehooksv1.MachineUpdateStatusFailed {
		response.Message = fmt.Sprintf("%s: %s", response.Message, reason)
	}

	return c.afterStep(ctx, machine, response)
}

// beforeStart reports whether the work on the node may start, and otherwise has filled in the response.
func (c *Client) beforeStart(
	ctx context.Context,
	machine *clusterv1.Machine,
	request *runtimehooksv1.UpdateMachineRequest,
	response *runtimehooksv1.UpdateMachineResponse,
) (bool, error) {
	if !util.IsControlPlaneMachine(machine) {
		superseded, err := c.superseded(ctx, machine)
		if err != nil {
			return false, err
		}

		if superseded {
			return false, c.giveUp(ctx, machine, response)
		}

		config, err := configOfMachine(request.Desired.BootstrapConfig)
		if err != nil {
			return false, err
		}

		wanted, err := targetOf(config, request.Desired.Machine.Spec.Version)
		if err == nil {
			err = c.checkOrder(ctx, clusterOf(machine.Namespace, machine.Spec.ClusterName), wanted.versions)
		}

		_, isRefused := errors.AsType[*RefusedError](err)
		_, isWaiting := errors.AsType[*waitError](err)

		switch {
		case isRefused:
			respond(response, runtimehooksv1.MachineUpdateStatusBlocked, err.Error())

			return false, nil
		case isWaiting:
			respond(response, runtimehooksv1.MachineUpdateStatusInProgress, err.Error())

			return false, nil
		case err != nil:
			return false, err
		}
	}

	return true, markStarted(ctx, c.client, c.apiReader, ctrlclient.ObjectKeyFromObject(machine))
}

// afterStep takes the markers off a machine whose update ended, and ends an update that cannot succeed and is no longer
// wanted.
func (c *Client) afterStep(
	ctx context.Context,
	machine *clusterv1.Machine,
	response *runtimehooksv1.UpdateMachineResponse,
) error {
	if response.Status != runtimehooksv1.ResponseStatusSuccess {
		return nil
	}

	switch response.UpdateStatus {
	case runtimehooksv1.MachineUpdateStatusFailed, runtimehooksv1.MachineUpdateStatusBlocked:
		superseded, err := c.superseded(ctx, machine)
		if err != nil || !superseded {
			return err
		}

		return c.giveUp(ctx, machine, response)
	case runtimehooksv1.MachineUpdateStatusInProgress:
		return nil
	case runtimehooksv1.MachineUpdateStatusCompleted, runtimehooksv1.MachineUpdateStatusCompletedButDirty:
		return clearMarkers(ctx, c.client, c.apiReader, ctrlclient.ObjectKeyFromObject(machine))
	default:
		// The handler leaves the status empty, and Cluster API derives it from the interval.
		if response.RetryAfterSeconds > 0 {
			return nil
		}

		return clearMarkers(ctx, c.client, c.apiReader, ctrlclient.ObjectKeyFromObject(machine))
	}
}

// superseded reports whether the pool of a worker has got another target since its update began. Cluster API gives a
// machine its new target only once the current update has ended.
func (c *Client) superseded(ctx context.Context, machine *clusterv1.Machine) (bool, error) {
	reference := metav1.GetControllerOf(machine)
	if reference == nil || reference.Kind != kindMachineSet {
		return false, nil
	}

	machineSet := &clusterv1.MachineSet{}

	err := c.client.Get(ctx, types.NamespacedName{Namespace: machine.Namespace, Name: reference.Name}, machineSet)
	if err != nil {
		return false, ignoreNotFound(err)
	}

	owner, err := c.ownerOf(ctx, machineSet)
	if err != nil || owner.deployment == nil {
		return false, ignoreNotFound(err)
	}

	upToDate, _ := mdutil.MachineTemplateUpToDate(&machineSet.Spec.Template, &owner.deployment.Spec.Template)

	return !upToDate, nil
}

// giveUp ends an update without reaching its target. Cluster API then moves the machine on to the current target. The
// handler keeps its own record on the Machine of what was installed.
func (c *Client) giveUp(
	ctx context.Context,
	machine *clusterv1.Machine,
	response *runtimehooksv1.UpdateMachineResponse,
) error {
	logging.FromContext(ctx).Info("Ending an in-place update whose target is no longer wanted",
		zap.String("namespace", machine.Namespace),
		zap.String("machine", machine.Name),
		zap.String("lastMessage", response.Message))

	err := clearMarkers(ctx, c.client, c.apiReader, ctrlclient.ObjectKeyFromObject(machine))
	if err != nil {
		return err
	}

	respond(response, runtimehooksv1.MachineUpdateStatusCompletedButDirty,
		"the pool has a new target, so this update was ended before it was done")
	response.RetryAfterSeconds = 0

	return nil
}

func respond(
	response *runtimehooksv1.UpdateMachineResponse,
	status runtimehooksv1.MachineUpdateStatus,
	message string,
) {
	response.Status = runtimehooksv1.ResponseStatusSuccess
	response.UpdateStatus = status
	response.Message = message
	response.RetryAfterSeconds = waitSeconds
}

// checkInstaller repeats the preflight immediately before an installer runs, and pins the image to the digest that was
// inspected.
func (c *Client) checkInstaller(
	ctx context.Context,
	request inplace.InstallerCheckRequest,
) (inplace.InstallerCheckResult, error) {
	pinned, err := c.installerFor(ctx, request)

	refused, isRefused := errors.AsType[*RefusedError](err)
	waiting, isWaiting := errors.AsType[*waitError](err)

	switch {
	case isRefused:
		return inplace.InstallerCheckResult{BlockedReason: refused.Message}, nil
	case isWaiting:
		return inplace.InstallerCheckResult{
			BlockedReason: waiting.message,
			RetryAfter:    waitSeconds * time.Second,
		}, nil
	case err != nil:
		return inplace.InstallerCheckResult{}, err
	default:
		return inplace.InstallerCheckResult{Image: pinned}, nil
	}
}

func (c *Client) installerFor(ctx context.Context, request inplace.InstallerCheckRequest) (string, error) {
	running, err := nodeOf(request.Machine)
	if err != nil {
		return "", err
	}

	// The node was asked a moment ago. The Machine status can be older.
	version, valid := talosVersionOf(request.RunningVersion)
	if valid {
		running.versions.Talos = version
	}

	running.addresses = request.Endpoints

	installer, err := ParseInstallerReference(request.Image, versionOfImage(request.Image))
	if err != nil {
		return "", err
	}

	_, err = CheckVersions(running.versions, Versions{
		Talos:      installer.TalosVersion(),
		Kubernetes: request.Machine.Spec.Version,
	})
	if err != nil {
		return "", err
	}

	owner, err := c.ownerOf(ctx, request.Machine)
	if err != nil {
		return "", err
	}

	err = c.checkQuorum(ctx, request.Machine)
	if err != nil {
		return "", err
	}

	return c.preflight(ctx, owner, installer, running)
}

// markStarted records on a Machine that the work on its node starts, and keeps a MachineHealthCheck from replacing the
// machine while its node reboots.
func markStarted(
	ctx context.Context,
	client ctrlclient.Client,
	reader ctrlclient.Reader,
	key types.NamespacedName,
) error {
	return patchMachine(ctx, client, reader, key, func(machine *clusterv1.Machine) {
		if machine.Annotations == nil {
			machine.Annotations = map[string]string{}
		}

		machine.Annotations[StartedAnnotation] = annotationTrue

		if _, exists := machine.Annotations[clusterv1.MachineSkipRemediationAnnotation]; !exists {
			machine.Annotations[clusterv1.MachineSkipRemediationAnnotation] = skipRemediationValue
		}
	})
}

// clearMarkers removes what markStarted wrote.
func clearMarkers(
	ctx context.Context,
	client ctrlclient.Client,
	reader ctrlclient.Reader,
	key types.NamespacedName,
) error {
	return patchMachine(ctx, client, reader, key, removeMarkers)
}

func removeMarkers(machine *clusterv1.Machine) {
	delete(machine.Annotations, StartedAnnotation)

	if machine.Annotations[clusterv1.MachineSkipRemediationAnnotation] == skipRemediationValue {
		delete(machine.Annotations, clusterv1.MachineSkipRemediationAnnotation)
	}
}

func hasMarkers(machine *clusterv1.Machine) bool {
	_, started := machine.Annotations[StartedAnnotation]

	return started || machine.Annotations[clusterv1.MachineSkipRemediationAnnotation] == skipRemediationValue
}

// patchMachine changes a Machine as it is on the server. The lock keeps an annotation that a user sets at the same
// time.
func patchMachine(
	ctx context.Context,
	client ctrlclient.Client,
	reader ctrlclient.Reader,
	key types.NamespacedName,
	mutate func(machine *clusterv1.Machine),
) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		machine := &clusterv1.Machine{}

		err := reader.Get(ctx, key, machine)
		if err != nil {
			return err //nolint:wrapcheck // Wrapped below. RetryOnConflict needs the plain error.
		}

		original := machine.DeepCopy()
		mutate(machine)

		if maps.Equal(original.Annotations, machine.Annotations) {
			return nil
		}

		patch := ctrlclient.MergeFromWithOptions(original, ctrlclient.MergeFromWithOptimisticLock{})

		return client.Patch(ctx, machine, patch)
	})
	if err != nil {
		return fmt.Errorf("failed to write the upgrade annotations of machine %s: %w", key, err)
	}

	return nil
}
