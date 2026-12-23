package inplace

import (
	"context"
	"fmt"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const markerReconcilerName = "in-place-upgrade-markers"

// MarkerReconciler removes the annotations of an in-place update from Machines without one. They are left behind when
// Cluster API drops an update without a last hook call, or when another controller writes back an old copy of the
// annotations. Without it such a machine would never be remediated again.
type MarkerReconciler struct {
	Client    ctrlclient.Client
	APIReader ctrlclient.Reader
}

// SetupWithManager registers the reconciler.
func (r *MarkerReconciler) SetupWithManager(manager ctrl.Manager, options controller.Options) error {
	marked := predicate.NewPredicateFuncs(func(object ctrlclient.Object) bool {
		machine, isMachine := object.(*clusterv1.Machine)

		return isMachine && hasMarkers(machine)
	})

	err := ctrl.NewControllerManagedBy(manager).
		Named(markerReconcilerName).
		For(&clusterv1.Machine{}).
		WithEventFilter(marked).
		WithOptions(options).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to setup the in-place upgrade marker reconciler: %w", err)
	}

	return nil
}

// Reconcile removes the annotations unless an update is under way.
func (r *MarkerReconciler) Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
	err := patchMachine(ctx, r.Client, r.APIReader, request.NamespacedName, func(machine *clusterv1.Machine) {
		if !updatingInPlace(machine) {
			removeMarkers(machine)
		}
	})
	if err != nil {
		return ctrl.Result{}, ignoreNotFound(err)
	}

	return ctrl.Result{}, nil
}
