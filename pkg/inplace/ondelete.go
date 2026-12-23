package inplace

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

const (
	poolStrategyReconcilerName = "in-place-upgrade-pool-strategy"

	// UpgradeHeldCondition is true on an opted-in MachineDeployment that will never update its outdated machines.
	UpgradeHeldCondition = "InPlaceUpgradeHeld"
	// OnDeleteReason is the reason of UpgradeHeldCondition when the rollout strategy is OnDelete.
	OnDeleteReason = "OnDeleteStrategy"
)

// PoolStrategyReconciler says on an opted-in MachineDeployment that its OnDelete strategy keeps machines outdated.
// Cluster API never calls a hook for such a MachineDeployment, so there is no other place for the reason. The Talos
// control plane provider reports the same in its own conditions.
type PoolStrategyReconciler struct {
	Client ctrlclient.Client
}

// SetupWithManager registers the reconciler.
func (r *PoolStrategyReconciler) SetupWithManager(manager ctrl.Manager, options controller.Options) error {
	err := ctrl.NewControllerManagedBy(manager).
		Named(poolStrategyReconcilerName).
		For(&clusterv1.MachineDeployment{}).
		WithOptions(options).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to setup the in-place upgrade pool strategy reconciler: %w", err)
	}

	return nil
}

// Reconcile sets or removes the condition.
func (r *PoolStrategyReconciler) Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
	deployment := &clusterv1.MachineDeployment{}

	err := r.Client.Get(ctx, request.NamespacedName, deployment)
	if err != nil {
		return ctrl.Result{}, ignoreNotFound(err)
	}

	message := heldByOnDelete(deployment)
	if message == conditions.GetMessage(deployment, UpgradeHeldCondition) {
		return ctrl.Result{}, nil
	}

	helper, err := patch.NewHelper(deployment, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to prepare patch of machine deployment %s: %w", request, err)
	}

	if message == "" {
		conditions.Delete(deployment, UpgradeHeldCondition)
	} else {
		conditions.Set(deployment, metav1.Condition{
			Type: UpgradeHeldCondition, Status: metav1.ConditionTrue, Reason: OnDeleteReason, Message: message,
		})
	}

	err = helper.Patch(ctx, deployment, patch.WithOwnedConditions{Conditions: []string{UpgradeHeldCondition}})
	if ignoreNotFound(err) != nil {
		return ctrl.Result{}, fmt.Errorf("failed to patch machine deployment %s: %w", request, err)
	}

	return ctrl.Result{}, nil
}

// heldByOnDelete returns why the outdated machines of a pool stay as they are, empty if they do not.
func heldByOnDelete(deployment *clusterv1.MachineDeployment) string {
	total, current := ptr.Deref(deployment.Status.Replicas, 0), ptr.Deref(deployment.Status.UpToDateReplicas, 0)

	if !(owner{annotations: deployment.Annotations}).wantsInPlace() ||
		deployment.Spec.Rollout.Strategy.Type != clusterv1.OnDeleteMachineDeploymentStrategyType || current >= total {
		return ""
	}

	return fmt.Sprintf("%d of %d machines are outdated and are not updated, because the rollout strategy type is %s: "+
		"set it to %s with maxSurge 0 and maxUnavailable 1 to update them",
		total-current, total, clusterv1.OnDeleteMachineDeploymentStrategyType,
		clusterv1.RollingUpdateMachineDeploymentStrategyType)
}
