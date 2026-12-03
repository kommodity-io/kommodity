package reconciler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"

	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockerimage "github.com/docker/docker/api/types/image"
	dockernetwork "github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	infrav1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta1"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
)

const (
	// dockerLBDefaultFrontendPort is the port CAPD's haproxy binds inside
	// the LB container when the DockerCluster carries no preset endpoint
	// port (the DockerCluster webhook defaults the spec port to 6443).
	dockerLBDefaultFrontendPort = 6443

	// dockerLBImage is the haproxy image CAPD uses for its load balancer;
	// the pre-created container must match so CAPD can manage its config.
	dockerLBImage = "kindest/haproxy:v20230606-42a2262b"

	// dockerLBLabels are the kind labels CAPD filters the LB container by.
	dockerLBLabelCluster = "io.x-k8s.kind.cluster"
	dockerLBLabelRole    = "io.x-k8s.kind.role"
	dockerLBRoleValue    = "external-load-balancer"

	// DockerLBHostEndpointAnnotation records the LB's host-published
	// endpoint (host port) for host-side access; the control plane
	// endpoint itself keeps the in-network address.
	DockerLBHostEndpointAnnotation = "kommodity.io/docker-lb-host-endpoint"
)

// DockerClusterLBReconciler pre-creates the cluster's load balancer
// container. Upstream CAPD publishes the LB's frontend port to a random
// host port; pre-creating the container with our own publish makes CAPD
// skip its creation (it finds the container by the kind labels and only
// manages the haproxy configuration). The reconciler also ensures the
// docker network CAPD hardcodes exists before the first container lands.
type DockerClusterLBReconciler struct {
	client.Client

	// LBs manages the load balancer container lifecycle. Required.
	LBs LBEnsurer
	// EnsureNetwork creates the docker network CAPD hardcodes when it is
	// missing. Optional: production uses DockerNetworkCIDRs; tests may
	// leave it nil to skip the daemon round-trip.
	EnsureNetwork func(ctx context.Context) error
}

// LBState is the ensured LB container's network placement: the IP on the
// kind network (in-cluster endpoint) and the host-published port for
// host-side access.
type LBState struct {
	// NetworkIP is the container's IP on the kind network; empty while
	// the container has not received an address yet.
	NetworkIP string
	// HostPort is the host-published port for the LB's frontend port.
	HostPort int
}

// LBEnsurer ensures the load balancer container exists publishing the
// given frontend port (host port 0 means docker-assigned random) and
// reports its network IP and host port; it is a seam for tests.
type LBEnsurer interface {
	EnsureLBContainer(ctx context.Context, clusterName string,
		frontendPort int, hostPort int) (LBState, error)
}

// Reconcile makes sure the LB container exists before CAPD's DockerCluster
// reconciler would create it, then records the endpoint (LB IP + frontend
// port) on the DockerCluster so kubeconfig, nodes, and in-process
// controllers all reach the API server through the LB, plus the
// host-published endpoint annotation for host-side access.
func (r *DockerClusterLBReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	dockerCluster := &infrav1.DockerCluster{}

	err := r.Get(ctx, req.NamespacedName, dockerCluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get DockerCluster %s: %w", req.NamespacedName, err)
	}

	if !dockerCluster.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	paused, err := r.clusterPaused(ctx, dockerCluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	if paused {
		// Hold while paused; the requeue makes an unpause take effect
		// even without a watch event.
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	if r.EnsureNetwork != nil {
		err = r.EnsureNetwork(ctx)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to ensure %q docker network: %w", dockerKindNetwork, err)
		}
	}

	return r.ensureLB(ctx, dockerCluster)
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

// recordEndpoint patches the DockerCluster control plane endpoint to the
// LB's network IP and the frontend port when either is unset (the CRD
// requires host and port together, so both are stamped in one patch;
// CAPD's backend then sees a complete endpoint and keeps it), and records
// the LB's host-published endpoint annotation for host-side access.
func (r *DockerClusterLBReconciler) recordEndpoint(
	ctx context.Context,
	dockerCluster *infrav1.DockerCluster,
	lbState LBState,
	frontendPort int,
) error {
	hostEndpoint := net.JoinHostPort("127.0.0.1", strconv.Itoa(lbState.HostPort))

	updated := dockerCluster.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}

	if updated.Spec.ControlPlaneEndpoint.Host == "" {
		updated.Spec.ControlPlaneEndpoint.Host = lbState.NetworkIP
		updated.Spec.ControlPlaneEndpoint.Port = frontendPort
	}

	updated.Annotations[DockerLBHostEndpointAnnotation] = hostEndpoint

	err := r.Patch(ctx, updated, client.MergeFrom(dockerCluster))
	if err != nil {
		return fmt.Errorf("failed to patch DockerCluster endpoint: %w", err)
	}

	return nil
}

// clusterPaused reports whether the reconciler should hold off: either the
// owning CAPI Cluster is paused (spec.paused) or the DockerCluster carries
// the cluster.x-k8s.io/paused annotation.
func (r *DockerClusterLBReconciler) clusterPaused(
	ctx context.Context,
	dockerCluster *infrav1.DockerCluster,
) (bool, error) {
	owner, err := capiutil.GetOwnerCluster(ctx, r.Client, dockerCluster.ObjectMeta)
	if err != nil {
		return false, fmt.Errorf("failed to get owner Cluster of DockerCluster %s: %w",
			client.ObjectKeyFromObject(dockerCluster), err)
	}

	if owner == nil {
		return annotations.HasPaused(dockerCluster), nil
	}

	return annotations.IsPaused(owner, dockerCluster), nil
}

// ensureLB ensures the LB container and records its endpoint on the
// DockerCluster.
func (r *DockerClusterLBReconciler) ensureLB(
	ctx context.Context,
	dockerCluster *infrav1.DockerCluster,
) (ctrl.Result, error) {
	// CAPD's haproxy binds the DockerCluster endpoint port (webhook
	// default 6443) inside the container; the host publish must map to
	// that same frontend port or host traffic reaches nothing.
	frontendPort := dockerCluster.Spec.ControlPlaneEndpoint.Port
	if frontendPort == 0 {
		frontendPort = dockerLBDefaultFrontendPort
	}

	// A preset endpoint (host set by the chart/user, without our host
	// endpoint annotation) pins the LB to the same host port. Otherwise
	// docker assigns a free host port, so several local clusters can run
	// concurrently. The annotation check matters: the first reconcile of
	// a dynamic cluster records the endpoint host itself, and without it
	// the next pass would misread the cluster as preset and recreate the
	// LB on a fixed port.
	hostPort := 0

	_, recorded := dockerCluster.Annotations[DockerLBHostEndpointAnnotation]
	if dockerCluster.Spec.ControlPlaneEndpoint.Host != "" && !recorded {
		hostPort = frontendPort
	}

	lbState, err := r.LBs.EnsureLBContainer(ctx, dockerCluster.Name, frontendPort, hostPort)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to ensure LB container for %s: %w", dockerCluster.Name, err)
	}

	if lbState.NetworkIP == "" {
		// The LB exists but has no IP on the kind network yet.
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	err = r.recordEndpoint(ctx, dockerCluster, lbState, frontendPort)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to record LB endpoint for %s: %w", dockerCluster.Name, err)
	}

	return ctrl.Result{}, nil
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
// it when the published frontend port does not match. hostPort 0 lets
// docker assign a free host port. It returns the container's network IP
// (empty while the container has no address yet) and host port.
func (p *runtimeLBEnsurer) EnsureLBContainer(ctx context.Context, clusterName string,
	frontendPort int, hostPort int) (LBState, error) {
	existing, err := p.listLB(ctx, clusterName, frontendPort)
	if errors.Is(err, ErrLBContainerNotFound) {
		// No container yet: create it below.
		return p.createLB(ctx, clusterName, frontendPort, hostPort)
	}

	if err != nil {
		return LBState{}, err
	}

	// The frontend binding always matches (a mismatched container was
	// recreated above); only the host publish may drift when the caller
	// moved from a pinned host port to a dynamic one.
	if hostPort == 0 || existing.hostPort == hostPort {
		return LBState{NetworkIP: existing.networkIP, HostPort: existing.hostPort}, nil
	}

	// Wrong host port mapping: remove so it is recreated below; CAPD
	// tolerates a missing container and rewrites the haproxy config.
	err = p.runtime.ContainerRemove(ctx, existing.id, dockercontainer.RemoveOptions{Force: true})
	if err != nil {
		return LBState{}, fmt.Errorf("failed to remove mismatched LB container: %w", err)
	}

	return p.createLB(ctx, clusterName, frontendPort, hostPort)
}

// lbContainerState is the resolved LB container view.
type lbContainerState struct {
	id        string
	hostPort  int
	networkIP string
}

// listLB returns the LB container state, or ErrLBContainerNotFound when it
// does not exist or does not publish the expected frontend port.
func (p *runtimeLBEnsurer) listLB(
	ctx context.Context,
	clusterName string,
	frontendPort int,
) (*lbContainerState, error) {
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

	portSpec := nat.Port(strconv.Itoa(frontendPort) + "/tcp")

	bindings, ok := inspected.HostConfig.PortBindings[portSpec]
	if !ok || len(bindings) == 0 {
		// Container exists but does not publish the frontend port CAPD's
		// haproxy binds; treat as absent so it is recreated.
		return nil, ErrLBContainerNotFound
	}

	state.hostPort, err = lbHostPort(inspected, portSpec)
	if err != nil {
		return nil, err
	}

	return state, nil
}

// lbHostPort resolves the host-published port for the given container port
// spec, reading docker's runtime binding when the publish was dynamic.
func lbHostPort(
	inspected dockercontainer.InspectResponse,
	portSpec nat.Port,
) (int, error) {
	// Prefer the runtime binding: it carries the actual port for both
	// pinned and docker-assigned publishes.
	if hostBindings := inspected.NetworkSettings.Ports[portSpec]; len(hostBindings) > 0 {
		parsed, err := strconv.Atoi(hostBindings[0].HostPort)
		if err != nil {
			return 0, fmt.Errorf("failed to parse LB host port %q: %w",
				hostBindings[0].HostPort, err)
		}

		return parsed, nil
	}

	// Container created but not started yet: fall back to the static
	// port binding declaration.
	bindings := inspected.HostConfig.PortBindings[portSpec]
	if len(bindings) == 0 || bindings[0].HostPort == "" || bindings[0].HostPort == "0" {
		return 0, fmt.Errorf("%w: no host port published for %s", ErrLBHostPortNotFound, portSpec)
	}

	parsed, err := strconv.Atoi(bindings[0].HostPort)
	if err != nil {
		return 0, fmt.Errorf("failed to parse LB host port %q: %w", bindings[0].HostPort, err)
	}

	return parsed, nil
}

// createLB pulls the haproxy image if needed, then creates and starts the
// LB container publishing frontendPort (hostPort 0 means docker-assigned).
func (p *runtimeLBEnsurer) createLB(ctx context.Context, clusterName string,
	frontendPort int, hostPort int) (LBState, error) {
	err := p.pullLBImage(ctx)
	if err != nil {
		return LBState{}, err
	}

	// CAPD's haproxy binds the frontend port, so the publish must map the
	// same container port.
	portSpec := nat.Port(strconv.Itoa(frontendPort) + "/tcp")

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
		return LBState{}, fmt.Errorf("failed to create LB container: %w", err)
	}

	err = p.runtime.ContainerStart(ctx, created.ID, dockercontainer.StartOptions{})
	if err != nil {
		// Remove the failed container so a later reconcile can retry the
		// creation cleanly instead of finding a matching, stopped one.
		removeErr := p.runtime.ContainerRemove(ctx, created.ID,
			dockercontainer.RemoveOptions{Force: true})

		return LBState{}, fmt.Errorf("failed to start LB container: %w (remove: %w)", err, removeErr)
	}

	inspected, err := p.runtime.ContainerInspect(ctx, created.ID)
	if err != nil {
		return LBState{}, fmt.Errorf("failed to inspect LB container: %w", err)
	}

	resolvedHostPort, err := lbHostPort(inspected, portSpec)
	if err != nil {
		return LBState{}, err
	}

	return LBState{NetworkIP: lbNetworkIP(inspected), HostPort: resolvedHostPort}, nil
}

// pullLBImage pulls the haproxy image; the pull response must be drained
// for the pull to complete.
func (p *runtimeLBEnsurer) pullLBImage(ctx context.Context) error {
	pullBody, err := p.runtime.ImagePull(ctx, dockerLBImage, dockerimage.PullOptions{})
	if err != nil {
		return fmt.Errorf("failed to pull LB image: %w", err)
	}

	_, copyErr := io.Copy(io.Discard, pullBody)
	closeErr := pullBody.Close()

	if copyErr != nil {
		return fmt.Errorf("failed to drain LB image pull: %w", copyErr)
	}

	if closeErr != nil {
		return fmt.Errorf("failed to close LB image pull: %w", closeErr)
	}

	return nil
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
