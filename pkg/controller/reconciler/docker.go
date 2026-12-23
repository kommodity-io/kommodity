package reconciler

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/test/infrastructure/container"
	docker_capi_reconcilers "sigs.k8s.io/cluster-api/test/infrastructure/docker/reconcilers"
	inmemoryruntime "sigs.k8s.io/cluster-api/test/infrastructure/inmemory/pkg/runtime"
	inmemoryserver "sigs.k8s.io/cluster-api/test/infrastructure/inmemory/pkg/server"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
	ctrl "sigs.k8s.io/controller-runtime"
)

// devMachineReconciliationTimeout covers bootstrap commands and image copies, which run inside
// one DevMachine reconcile. Upstream uses the same value.
const devMachineReconciliationTimeout = 5 * time.Minute

type dockerModule struct{}

// NewDockerModule creates a new module for Docker CAPI.
func NewDockerModule() Module {
	return &dockerModule{}
}

// Name returns the name of the module.
func (m *dockerModule) Name() config.Provider {
	return config.ProviderDocker
}

// Setup sets up the Docker CAPI controllers.
func (m *dockerModule) Setup(ctx context.Context, deps SetupDeps) error {
	return setupDocker(ctx, deps.Manager, deps.ClusterCache, deps.Options)
}

func setupDocker(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, opt controller.Options) error {
	logger := logging.FromContext(ctx)

	runtimeClient, err := container.NewDockerClient()
	if err != nil {
		return fmt.Errorf("failed to create docker client: %w", err)
	}

	// The reconcilers refuse to start without the in-memory backend. Kommodity only supports the
	// docker backend, so these are never started and open no ports.
	inMemoryManager := inmemoryruntime.NewManager(manager.GetScheme())
	inMemoryMux := &inmemoryserver.WorkloadClustersMux{}

	logger.Info("Setting up DevCluster controller")

	err = (&docker_capi_reconcilers.DevCluster{
		Client:           manager.GetClient(),
		ContainerRuntime: runtimeClient,
		InMemoryManager:  inMemoryManager,
		APIServerMux:     inMemoryMux,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup DevCluster controller: %w", err)
	}

	logger.Info("Setting up DevMachine controller")

	machineOpt := opt
	machineOpt.ReconciliationTimeout = devMachineReconciliationTimeout

	err = (&docker_capi_reconcilers.DevMachine{
		Client:           manager.GetClient(),
		ContainerRuntime: runtimeClient,
		ClusterCache:     clusterCache,
		InMemoryManager:  inMemoryManager,
		APIServerMux:     inMemoryMux,
	}).SetupWithManager(ctx, manager, machineOpt)
	if err != nil {
		return fmt.Errorf("failed to setup DevMachine controller: %w", err)
	}

	return nil
}
