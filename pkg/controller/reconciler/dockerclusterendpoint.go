package reconciler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"

	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockerimage "github.com/docker/docker/api/types/image"
	dockernetwork "github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	infrav1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
)

const (
	// dockerLBContainerPort is the LB's frontend port inside the container.
	// CAPD's haproxy binds the endpoint port, which the DockerCluster
	// webhook defaults to this value.
	dockerLBContainerPort = 6443

	// dockerLBImage is the haproxy image CAPD uses for its load balancer;
	// the pre-created container must match so CAPD can manage its config.
	dockerLBImage = "kindest/haproxy:v20230606-42a2262b"

	// dockerLBLabels are the kind labels CAPD filters the LB container by.
	dockerLBLabelCluster = "io.x-k8s.kind.cluster"
	dockerLBLabelRole    = "io.x-k8s.kind.role"
	dockerLBRoleValue    = "external-load-balancer"
)

// DockerClusterLBReconciler pre-creates the cluster's load balancer
// container with a fixed host port publish. CAPD publishes the LB's
// container port to a random host port; a fixed publish keeps the
// endpoint stable for host-side access. Pre-creating the container makes
// CAPD skip its own (random-port) creation: it finds the container by
// the kind labels and only manages its haproxy configuration.
type DockerClusterLBReconciler struct {
	client.Client

	// LBs manages the load balancer container lifecycle. Required.
	LBs LBEnsurer
}

// LBEnsurer ensures the load balancer container exists with the expected
// host port publish and reports the container's IP on the kind network;
// it is a seam for tests.
type LBEnsurer interface {
	EnsureLBContainer(ctx context.Context, clusterName string, hostPort int) (string, error)
}

// Reconcile makes sure the LB container exists before CAPD's DockerCluster
// reconciler would create it with a random host port, then records the
// endpoint (LB IP + port) on the DockerCluster so kubeconfig, nodes, and
// in-process controllers all reach the API server through the LB.
// No-op once ensured.
func (r *DockerClusterLBReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	dockerCluster := &infrav1.DockerCluster{}

	err := r.Get(ctx, req.NamespacedName, dockerCluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get DockerCluster %s: %w", req.NamespacedName, err)
	}

	if !dockerCluster.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// The chart stamps no endpoint, so the fixed LB port comes from us.
	hostPort := dockerCluster.Spec.ControlPlaneEndpoint.Port
	if hostPort == 0 {
		hostPort = dockerLBContainerPort
	}

	lbIP, err := r.LBs.EnsureLBContainer(ctx, dockerCluster.Name, hostPort)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to ensure LB container for %s: %w", dockerCluster.Name, err)
	}

	if lbIP == "" {
		// The LB exists but has no IP on the kind network yet.
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	err = r.recordEndpoint(ctx, dockerCluster, lbIP, hostPort)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to record LB endpoint for %s: %w", dockerCluster.Name, err)
	}

	return ctrl.Result{}, nil
}

// recordEndpoint patches the DockerCluster control plane endpoint to the
// LB's network IP and the fixed LB port when either is unset. The CRD
// requires host and port together, so both are stamped in one patch;
// CAPD's backend then sees a complete endpoint and keeps it.
func (r *DockerClusterLBReconciler) recordEndpoint(
	ctx context.Context,
	dockerCluster *infrav1.DockerCluster,
	lbIP string,
	port int,
) error {
	if dockerCluster.Spec.ControlPlaneEndpoint.Host != "" &&
		dockerCluster.Spec.ControlPlaneEndpoint.Port != 0 {
		return nil
	}

	updated := dockerCluster.DeepCopy()
	updated.Spec.ControlPlaneEndpoint.Host = lbIP
	updated.Spec.ControlPlaneEndpoint.Port = port

	err := r.Patch(ctx, updated, client.MergeFrom(dockerCluster))
	if err != nil {
		return fmt.Errorf("failed to patch DockerCluster endpoint: %w", err)
	}

	return nil
}

// SetupWithManager registers the docker-cluster LB reconciler.
func (r *DockerClusterLBReconciler) SetupWithManager(
	_ context.Context,
	mgr ctrl.Manager,
	opt ctrlcontroller.Options,
) error {
	if r.Client == nil || r.LBs == nil {
		return fmt.Errorf("docker-cluster-lb reconciler: %w", ErrLBReconcilerMissingDependency)
	}

	err := ctrl.NewControllerManagedBy(mgr).
		Named("dockerclusterlb").
		For(&infrav1.DockerCluster{}).
		WithOptions(opt).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to setup docker-cluster-lb reconciler: %w", err)
	}

	return nil
}

// runtimeLBEnsurer manages the LB container via the docker API.
type runtimeLBEnsurer struct {
	runtime dockerRuntime
}

// dockerRuntime is the docker API subset used for LB management (satisfied
// by *dockerclient.Client).
type dockerRuntime interface {
	ContainerList(ctx context.Context, options dockercontainer.ListOptions) ([]dockercontainer.Summary, error)
	ContainerInspect(ctx context.Context, containerID string) (dockercontainer.InspectResponse, error)
	ContainerRemove(ctx context.Context, containerID string, options dockercontainer.RemoveOptions) error
	ContainerCreate(
		ctx context.Context,
		config *dockercontainer.Config,
		hostConfig *dockercontainer.HostConfig,
		networkingConfig *dockernetwork.NetworkingConfig,
		platform *ocispec.Platform,
		containerName string,
	) (dockercontainer.CreateResponse, error)
	ImagePull(ctx context.Context, ref string, options dockerimage.PullOptions) (io.ReadCloser, error)
	ContainerStart(ctx context.Context, containerID string, options dockercontainer.StartOptions) error
}

// EnsureLBContainer creates the LB container if it is missing, or recreates
// it when the published host port does not match the endpoint port. It
// returns the container's IP on the kind network, or an empty string when
// the container has no IP yet.
func (p *runtimeLBEnsurer) EnsureLBContainer(ctx context.Context, clusterName string,
	hostPort int) (string, error) {
	existing, err := p.listLB(ctx, clusterName)
	if errors.Is(err, ErrLBContainerNotFound) {
		// No container yet: create it below.
		return p.createLB(ctx, clusterName, hostPort)
	}

	if err != nil {
		return "", err
	}

	if existing.hostPort == hostPort {
		return existing.networkIP, nil
	}

	// Wrong port mapping: remove so it is recreated below; CAPD
	// tolerates a missing container and rewrites the haproxy config.
	err = p.runtime.ContainerRemove(ctx, existing.id, dockercontainer.RemoveOptions{Force: true})
	if err != nil {
		return "", fmt.Errorf("failed to remove mismatched LB container: %w", err)
	}

	return p.createLB(ctx, clusterName, hostPort)
}

// lbContainerState is the resolved LB container view.
type lbContainerState struct {
	id        string
	hostPort  int
	networkIP string
}

// listLB returns the LB container state, or nil when it does not exist.
func (p *runtimeLBEnsurer) listLB(ctx context.Context, clusterName string) (*lbContainerState, error) {
	listFilter := filters.NewArgs(
		filters.Arg("label", dockerLBLabelCluster+"="+clusterName),
		filters.Arg("label", dockerLBLabelRole+"="+dockerLBRoleValue),
	)

	summaries, err := p.runtime.ContainerList(ctx, dockercontainer.ListOptions{
		All:     true,
		Filters: listFilter,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list LB containers: %w", err)
	}

	if len(summaries) == 0 {
		return nil, ErrLBContainerNotFound
	}

	inspected, err := p.runtime.ContainerInspect(ctx, summaries[0].ID)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect LB container: %w", err)
	}

	state := &lbContainerState{
		id:        inspected.ID,
		networkIP: lbNetworkIP(inspected),
	}

	portSpec := nat.Port(strconv.Itoa(dockerLBContainerPort) + "/tcp")
	if bindings := inspected.HostConfig.PortBindings[portSpec]; len(bindings) > 0 {
		parsed, parseErr := strconv.Atoi(bindings[0].HostPort)
		if parseErr != nil {
			return nil, fmt.Errorf("failed to parse LB host port %q: %w", bindings[0].HostPort, parseErr)
		}

		state.hostPort = parsed
	}

	return state, nil
}

// createLB pulls the haproxy image if needed, then creates and starts the
// LB container with the fixed publish.
func (p *runtimeLBEnsurer) createLB(ctx context.Context, clusterName string,
	hostPort int) (string, error) {
	pullBody, err := p.runtime.ImagePull(ctx, dockerLBImage, dockerimage.PullOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to pull LB image: %w", err)
	}

	// The pull response must be drained for the pull to complete.
	_, copyErr := io.Copy(io.Discard, pullBody)
	closeErr := pullBody.Close()

	if copyErr != nil {
		return "", fmt.Errorf("failed to drain LB image pull: %w", copyErr)
	}

	if closeErr != nil {
		return "", fmt.Errorf("failed to close LB image pull: %w", closeErr)
	}

	portSpec := nat.Port(strconv.Itoa(dockerLBContainerPort) + "/tcp")

	// No Cmd override: the image entrypoint already runs haproxy with
	// the shipped default config; CAPD rewrites it via UpdateConfiguration.
	config := &dockercontainer.Config{
		Image: dockerLBImage,
		Labels: map[string]string{
			dockerLBLabelCluster: clusterName,
			dockerLBLabelRole:    dockerLBRoleValue,
		},
	}

	hostConfig := &dockercontainer.HostConfig{
		PortBindings: nat.PortMap{
			portSpec: []nat.PortBinding{{HostPort: strconv.Itoa(hostPort)}},
		},
	}

	networkingConfig := &dockernetwork.NetworkingConfig{
		EndpointsConfig: map[string]*dockernetwork.EndpointSettings{
			dockerKindNetwork: {},
		},
	}

	created, err := p.runtime.ContainerCreate(ctx, config, hostConfig, networkingConfig, nil, clusterName+"-lb")
	if err != nil {
		return "", fmt.Errorf("failed to create LB container: %w", err)
	}

	err = p.runtime.ContainerStart(ctx, created.ID, dockercontainer.StartOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to start LB container: %w", err)
	}

	inspected, err := p.runtime.ContainerInspect(ctx, created.ID)
	if err != nil {
		return "", fmt.Errorf("failed to inspect LB container: %w", err)
	}

	return lbNetworkIP(inspected), nil
}

// lbNetworkIP returns the container's IP on the kind network, or an empty
// string when it has none yet.
func lbNetworkIP(inspected dockercontainer.InspectResponse) string {
	endpoint, ok := inspected.NetworkSettings.Networks[dockerKindNetwork]
	if !ok {
		return ""
	}

	return endpoint.IPAddress
}

// NewRuntimeLBEnsurer builds the production LBEnsurer from the environment
// docker client.
func NewRuntimeLBEnsurer() (LBEnsurer, error) {
	cli, err := newDockerEnvClient()
	if err != nil {
		return nil, err
	}

	return &runtimeLBEnsurer{runtime: cli}, nil
}
