package reconciler

import (
	"context"
	"fmt"

	"github.com/go-logr/zapr"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/kommodity-io/kommodity/pkg/logging"
	bootstrap_controller "github.com/siderolabs/cluster-api-bootstrap-provider-talos/controllers"
	control_plane_controller "github.com/siderolabs/cluster-api-control-plane-provider-talos/controllers"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

const controlPlaneRecorderName = "taloscontrolplane-controller"

type talosModule struct{}

// NewTalosModule creates a new module for Talos CAPI.
func NewTalosModule() Module {
	return &talosModule{}
}

// Name returns the name of the module.
func (m *talosModule) Name() config.Provider {
	return config.ProviderTalos
}

// Setup sets up the Talos CAPI controllers.
func (m *talosModule) Setup(ctx context.Context, deps SetupDeps) error {
	return setupTalos(ctx, deps.Manager, deps.ClusterCache, deps.InPlace, deps.Options)
}

func setupTalos(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, inPlace *inplace.Client, opt controller.Options) error {
	logger := logging.FromContext(ctx)

	logger.Info("Setting up TalosConfig controller")

	err := setupTalosConfigWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup TalosConfig controller: %w", err)
	}

	logger.Info("Setting up TalosControlPlane controller")

	err = setupTalosControlPlaneWithManager(ctx, manager, clusterCache, inPlace, opt)
	if err != nil {
		return fmt.Errorf("failed to setup TalosControlPlane controller: %w", err)
	}

	return nil
}

func setupTalosConfigWithManager(ctx context.Context, manager ctrl.Manager,
	opt controller.Options) error {
	err := (&bootstrap_controller.TalosConfigReconciler{
		Client: manager.GetClient(),
		Log:    zapr.NewLogger(logging.FromContext(ctx)),
		Scheme: manager.GetScheme(),
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup TalosConfig controller: %w", err)
	}

	return nil
}

func setupTalosControlPlaneWithManager(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, inPlace *inplace.Client, opt controller.Options) error {
	// GetEventRecorder would write to events.k8s.io, see coreEventRecorder.
	recorder := manager.GetEventRecorderFor(controlPlaneRecorderName) //nolint:staticcheck // See above.

	err := (&control_plane_controller.TalosControlPlaneReconciler{
		Client:        manager.GetClient(),
		APIReader:     manager.GetAPIReader(),
		Log:           zapr.NewLogger(logging.FromContext(ctx)),
		Scheme:        manager.GetScheme(),
		ClusterCache:  clusterCache,
		RuntimeClient: inPlace.ForControlPlane(),
		Recorder:      coreEventRecorder{recorder: recorder},
	}).SetupWithManager(manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup TalosControlPlane controller: %w", err)
	}

	return nil
}
