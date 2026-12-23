package reconciler

import (
	"context"
	"fmt"
	"time"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/core/reconcilers/cluster"
	"sigs.k8s.io/cluster-api/core/reconcilers/clusterclass"
	"sigs.k8s.io/cluster-api/core/reconcilers/clusterresourceset"
	"sigs.k8s.io/cluster-api/core/reconcilers/clusterresourcesetbinding"
	"sigs.k8s.io/cluster-api/core/reconcilers/machine"
	"sigs.k8s.io/cluster-api/core/reconcilers/machinedeployment"
	"sigs.k8s.io/cluster-api/core/reconcilers/machinehealthcheck"
	"sigs.k8s.io/cluster-api/core/reconcilers/machinehealthcheck/cel"
	"sigs.k8s.io/cluster-api/core/reconcilers/machineset"
	"sigs.k8s.io/cluster-api/core/setup"
	"sigs.k8s.io/cluster-api/pkg/dynamiccache"
	runtimeclient "sigs.k8s.io/cluster-api/pkg/runtimesdk/client"
	"sigs.k8s.io/cluster-api/util/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

const (
	// dynamicCacheName identifies the cache CAPI uses for infrastructure machines and bootstrap configs.
	dynamicCacheName = "kommodity"

	// mhcProgramCacheTTL is how long a compiled MachineHealthCheck expression is kept, as in upstream CAPI.
	mhcProgramCacheTTL = time.Hour
)

type coreModule struct {
	remoteGrace time.Duration
}

// NewCoreModule creates a new module for core capi.
func NewCoreModule(remoteGrace time.Duration) Module {
	return &coreModule{
		remoteGrace: remoteGrace,
	}
}

// Name returns the name of the module.
func (m *coreModule) Name() config.Provider {
	return config.ProviderCapi
}

// Setup sets up the core CAPI controllers.
func (m *coreModule) Setup(ctx context.Context, deps SetupDeps) error {
	return setupCAPI(ctx, deps.Manager, deps.ClusterCache, deps.InPlace, deps.Options, m.remoteGrace)
}

//nolint:funlen // Too long due to many error checks and setup steps, no real complexity here
func setupCAPI(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, runtimeClient runtimeclient.Client, opt controller.Options,
	remoteConnectionGracePeriod time.Duration) error {
	logger := logging.FromContext(ctx)

	dynamicCache, err := setup.NewDynamicCache(manager, dynamicCacheName, "")
	if err != nil {
		return fmt.Errorf("failed to create dynamic cache: %w", err)
	}

	logger.Info("Setting up ClusterClass controller")

	err = setupClusterClassWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterClass controller: %w", err)
	}

	logger.Info("Setting up Cluster controller")

	err = setupClusterWithManager(ctx, manager, clusterCache, opt, remoteConnectionGracePeriod)
	if err != nil {
		return fmt.Errorf("failed to setup cluster controller: %w", err)
	}

	logger.Info("Setting up Machine controller")

	err = setupMachineWithManager(ctx, manager, clusterCache, dynamicCache, runtimeClient, opt,
		remoteConnectionGracePeriod)
	if err != nil {
		return fmt.Errorf("failed to setup Machine controller: %w", err)
	}

	logger.Info("Setting up MachineSet controller")

	err = setupMachineSetWithManager(ctx, manager, clusterCache, dynamicCache, opt)
	if err != nil {
		return fmt.Errorf("failed to setup MachineSet controller: %w", err)
	}

	logger.Info("Setting up MachineDeployment controller")

	err = setupMachineDeploymentWithManager(ctx, manager, runtimeClient, opt)
	if err != nil {
		return fmt.Errorf("failed to setup MachineDeployment controller: %w", err)
	}

	logger.Info("Setting up ClusterResourceSet controller")

	err = setupClusterResourceSetWithManager(ctx, manager, clusterCache, opt)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterResourceSet controller: %w", err)
	}

	logger.Info("Setting up ClusterResourceSetBinding controller")

	err = setupClusterResourceSetBindingWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterResourceSetBinding controller: %w", err)
	}

	logger.Info("Setting up MachineHealthCheck controller")

	err = setupMachineHealthCheckWithManager(ctx, manager, clusterCache, opt)
	if err != nil {
		return fmt.Errorf("failed to setup MachineHealthCheck controller: %w", err)
	}

	return nil
}

func setupClusterWithManager(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, opt controller.Options,
	remoteConnectionGracePeriod time.Duration) error {
	err := (&cluster.Reconciler{
		Client:                      manager.GetClient(),
		APIReader:                   manager.GetAPIReader(),
		ClusterCache:                clusterCache,
		RemoteConnectionGracePeriod: remoteConnectionGracePeriod,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup Cluster: %w", err)
	}

	return nil
}

func setupClusterClassWithManager(ctx context.Context, manager ctrl.Manager, opt controller.Options) error {
	err := (&clusterclass.Reconciler{
		Client: manager.GetClient(),
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterClass: %w", err)
	}

	return nil
}

func setupMachineWithManager(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, dynamicCache dynamiccache.DynamicCache,
	runtimeClient runtimeclient.Client, opt controller.Options,
	remoteConnectionGracePeriod time.Duration) error {
	err := (&machine.Reconciler{
		Client:                      manager.GetClient(),
		APIReader:                   manager.GetAPIReader(),
		ClusterCache:                clusterCache,
		DynamicCache:                dynamicCache,
		RuntimeClient:               runtimeClient,
		RemoteConditionsGracePeriod: remoteConnectionGracePeriod,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup Machine: %w", err)
	}

	return nil
}

func setupMachineDeploymentWithManager(ctx context.Context, manager ctrl.Manager,
	runtimeClient runtimeclient.Client, opt controller.Options) error {
	err := (&machinedeployment.Reconciler{
		Client:        manager.GetClient(),
		APIReader:     manager.GetAPIReader(),
		RuntimeClient: runtimeClient,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup MachineDeployment: %w", err)
	}

	return nil
}

func setupMachineSetWithManager(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, dynamicCache dynamiccache.DynamicCache, opt controller.Options) error {
	err := (&machineset.Reconciler{
		Client:       manager.GetClient(),
		APIReader:    manager.GetAPIReader(),
		ClusterCache: clusterCache,
		DynamicCache: dynamicCache,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup MachineSet: %w", err)
	}

	return nil
}

func setupMachineHealthCheckWithManager(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, opt controller.Options) error {
	err := (&machinehealthcheck.Reconciler{
		Client:       manager.GetClient(),
		ClusterCache: clusterCache,
		ProgramCache: cache.New[cel.ProgramEntry](ctx, mhcProgramCacheTTL),
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup MachineHealthCheck: %w", err)
	}

	return nil
}

func setupClusterResourceSetWithManager(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, opt controller.Options) error {
	err := (&clusterresourceset.Reconciler{
		Client:       manager.GetClient(),
		ClusterCache: clusterCache,
	}).SetupWithManager(ctx, manager, opt, manager.GetCache())
	if err != nil {
		return fmt.Errorf("failed to setup ClusterResourceSet: %w", err)
	}

	return nil
}

func setupClusterResourceSetBindingWithManager(
	ctx context.Context,
	manager ctrl.Manager,
	opt controller.Options) error {
	err := (&clusterresourcesetbinding.Reconciler{
		Client: manager.GetClient(),
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup ClusterResourceSetBinding: %w", err)
	}

	return nil
}
