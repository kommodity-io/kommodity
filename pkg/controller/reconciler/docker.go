package reconciler

import (
	"context"
	"fmt"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/network"
	dockerclient "github.com/docker/docker/client"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/test/infrastructure/container"
	docker_capi_controller "sigs.k8s.io/cluster-api/test/infrastructure/docker/controllers"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
	ctrl "sigs.k8s.io/controller-runtime"
)

// dockerKindNetwork is the docker network upstream CAPD hardcodes for both
// machine containers and the load balancer (DefaultNetwork = "kind").
const dockerKindNetwork = "kind"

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
	clusterCache clustercache.ClusterCache, opt ctrlcontroller.Options) error {
	logger := logging.FromContext(ctx)

	// Construction only: the docker client does not dial the daemon, so
	// cloud-only installations without a Docker daemon still come up.
	// The daemon is first touched when a DockerCluster is reconciled
	// (ensureKindNetwork in the LB reconciler).
	runtimeClient, err := container.NewDockerClient()
	if err != nil {
		return fmt.Errorf("failed to create docker client: %w", err)
	}

	logger.Info("Setting up DockerCluster controller")

	err = setupDockerClusterWithManager(ctx, manager, runtimeClient, opt)
	if err != nil {
		return fmt.Errorf("failed to setup DockerCluster controller: %w", err)
	}

	logger.Info("Setting up DockerMachine controller")

	err = setupDockerMachineWithManager(ctx, manager, clusterCache, runtimeClient, opt)
	if err != nil {
		return fmt.Errorf("failed to setup DockerMachine controller: %w", err)
	}

	logger.Info("Setting up Docker Talos bootstrap controller")

	err = setupDockerTalosWithManager(ctx, manager, clusterCache, runtimeClient, opt)
	if err != nil {
		return fmt.Errorf("failed to setup Docker Talos bootstrap controller: %w", err)
	}

	logger.Info("Setting up DockerCluster endpoint controller")

	err = setupDockerClusterLBWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup DockerCluster endpoint controller: %w", err)
	}

	return nil
}

func setupDockerClusterWithManager(ctx context.Context, manager ctrl.Manager,
	runtimeClient container.Runtime, opt ctrlcontroller.Options) error {
	err := (&docker_capi_controller.DockerClusterReconciler{
		Client:           manager.GetClient(),
		ContainerRuntime: runtimeClient,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup docker cluster: %w", err)
	}

	return nil
}

func setupDockerMachineWithManager(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, runtimeClient container.Runtime, opt ctrlcontroller.Options) error {
	err := (&docker_capi_controller.DockerMachineReconciler{
		Client:           manager.GetClient(),
		ContainerRuntime: runtimeClient,
		ClusterCache:     clusterCache,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup docker machine: %w", err)
	}

	return nil
}

func setupDockerTalosWithManager(ctx context.Context, manager ctrl.Manager,
	clusterCache clustercache.ClusterCache, runtimeClient container.Runtime,
	opt ctrlcontroller.Options) error {
	talos, err := NewTalosMaintenanceClient()
	if err != nil {
		return fmt.Errorf("failed to create maintenance client: %w", err)
	}

	err = (&DockerTalosReconciler{
		Client:       manager.GetClient(),
		ClusterCache: clusterCache,
		IPs:          &runtimeContainerIPs{runtime: runtimeClient},
		Talos:        talos,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup docker talos bootstrap: %w", err)
	}

	return nil
}

// ensureKindNetwork creates the docker network upstream CAPD hardcodes if it
// is missing. Idempotent: an existing network is left untouched.
func ensureKindNetwork(ctx context.Context) error {
	_, err := DockerNetworkCIDRs(ctx)

	return err
}

// DockerNetworkCIDRs ensures the docker network upstream CAPD hardcodes
// (DefaultNetwork = "kind") exists and returns its subnets. Used both to
// make the network available before the first container is created and to
// exclude the subnets from the process proxy environment, so containers
// created by in-process CAPD controllers bypass the proxy.
func DockerNetworkCIDRs(ctx context.Context) ([]string, error) {
	cli, err := newDockerEnvClient()
	if err != nil {
		return nil, err
	}

	defer cli.Close() //nolint:errcheck // short-lived client; close failure is not actionable

	inspect, err := cli.NetworkInspect(ctx, dockerKindNetwork, network.InspectOptions{})
	if err != nil {
		_, err = cli.NetworkCreate(ctx, dockerKindNetwork, network.CreateOptions{
			Driver: "bridge",
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create network: %w", err)
		}

		inspect, err = cli.NetworkInspect(ctx, dockerKindNetwork, network.InspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("failed to inspect network after creation: %w", err)
		}
	}

	cidrs := make([]string, 0, len(inspect.IPAM.Config))
	for _, cfg := range inspect.IPAM.Config {
		cidrs = append(cidrs, cfg.Subnet)
	}

	return cidrs, nil
}

// newDockerEnvClient builds an environment-configured docker client with
// API version negotiation; callers own closing it.
func newDockerEnvClient() (*dockerclient.Client, error) {
	client, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv,
		dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("failed to create docker client: %w", err)
	}

	return client, nil
}

// runtimeContainerIPs resolves machine container IPs through the shared
// container runtime client.
type runtimeContainerIPs struct {
	runtime container.Runtime
}

// ContainerIP returns the container's first network IP, or an empty string
// when the container has no IP yet (still being created).
func (r *runtimeContainerIPs) ContainerIP(ctx context.Context, containerName string) (string, error) {
	containerIP, _, err := r.runtime.GetContainerIPs(ctx, containerName)
	if err != nil {
		// CAPD has not created the machine container yet: wait, don't error.
		if cerrdefs.IsNotFound(err) {
			return "", nil
		}

		return "", fmt.Errorf("failed to get container IPs for %s: %w", containerName, err)
	}

	return containerIP, nil
}

func setupDockerClusterLBWithManager(ctx context.Context, manager ctrl.Manager,
	opt ctrlcontroller.Options) error {
	lbs, err := NewRuntimeLBEnsurer()
	if err != nil {
		return fmt.Errorf("failed to create LB ensurer: %w", err)
	}

	err = (&DockerClusterLBReconciler{
		Client:        manager.GetClient(),
		LBs:           lbs,
		EnsureNetwork: ensureKindNetwork,
	}).SetupWithManager(ctx, manager, opt)
	if err != nil {
		return fmt.Errorf("failed to setup docker cluster LB: %w", err)
	}

	return nil
}
