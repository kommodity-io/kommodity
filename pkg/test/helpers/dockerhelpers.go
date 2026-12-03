package helpers

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockernetwork "github.com/docker/docker/api/types/network"
	dockerclient "github.com/docker/docker/client"
	"github.com/stretchr/testify/require"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s_wait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// dockerKindNetworkName matches the network upstream CAPD hardcodes
	// (DefaultNetwork = "kind") and kommodity's ensureKindNetwork creates.
	dockerKindNetworkName = "kind"

	// dockerSocketBind mounts the host docker daemon into kommodity so
	// in-process CAPD controllers can create machine containers.
	dockerSocketBind         = "/var/run/docker.sock:/var/run/docker.sock"
	dockerKommodityAPIPort   = "5000/tcp"
	dockerKommodityProviders = "docker"

	// dockerTeardownTimeout bounds the kommodity container termination.
	dockerTeardownTimeout = 30 * time.Second

	// dockerContainerCleanupTimeout bounds the wait for the workload
	// cluster's machine and load balancer containers to disappear.
	dockerContainerCleanupTimeout = 3 * time.Minute

	// dockerCleanupPollInterval paces the container cleanup wait.
	dockerCleanupPollInterval = 2 * time.Second

	// dockerLBLabelCluster is the kind label CAPD stamps on all containers
	// belonging to one cluster (machine containers and the load balancer).
	dockerLBLabelCluster = "io.x-k8s.kind.cluster"
)

// DockerInfra selects the chart's default values (Docker provider).
type DockerInfra struct{}

// ValuesFile returns the default values file.
func (DockerInfra) ValuesFile() string { return "values.yaml" }

// Overrides returns no overrides: the Docker provider runs with defaults.
func (DockerInfra) Overrides() map[string]any { return map[string]any{} }

// DockerTestEnvironment is a standalone environment for Docker provider
// integration tests: kommodity runs in a container attached to the "kind"
// docker network with the docker socket mounted, so in-process CAPD
// controllers create machine containers on that network and the
// maintenance-API reconciler reaches node IPs directly.
type DockerTestEnvironment struct {
	Kommodity    tc.Container
	KommodityCfg *rest.Config
	Postgres     tc.Container
	// ClusterName and Namespace identify the Helm release backing the
	// workload cluster, so Teardown can uninstall it and wait for the
	// CAPD-created containers to disappear.
	ClusterName string
	Namespace   string
}

// SetupDockerContainers boots the Docker-provider test environment. It
// reuses the host's existing "kind" network when present (kommodity itself
// ensures it on startup) and mounts the host docker socket into kommodity.
func SetupDockerContainers(t *testing.T) DockerTestEnvironment {
	t.Helper()

	ctx := context.Background()

	err := ensureDockerKindNetwork(ctx)
	require.NoError(t, err, "kind docker network must exist")

	postgres, err := startPostgresContainer(ctx, dockerKindNetworkName)
	require.NoError(t, err, "postgres container must start")

	kommodity, cfg, err := startDockerKommodityContainer(ctx)
	require.NoError(t, err)

	return DockerTestEnvironment{
		Kommodity:    kommodity,
		KommodityCfg: cfg,
		Postgres:     postgres,
	}
}

// Teardown removes the workload cluster and its CAPD-created containers
// (machine containers and the load balancer are separate host-daemon
// containers; they survive their controller), then terminates the kommodity
// and postgres test containers. Every step is best-effort so a failure in
// an earlier step cannot leak the rest.
func (e DockerTestEnvironment) Teardown() {
	ctx := context.Background()

	if e.ClusterName != "" && e.KommodityCfg != nil {
		uninstallDockerWorkloadCluster(ctx, e.KommodityCfg, e.ClusterName, e.Namespace)
		waitForDockerClusterContainersGone(ctx, e.ClusterName)
	}

	teardownCtx, cancel := context.WithTimeout(ctx, dockerTeardownTimeout)
	defer cancel()

	_ = e.Kommodity.Terminate(teardownCtx) // best-effort teardown
	_ = e.Postgres.Terminate(teardownCtx)  // best-effort teardown
}

// uninstallDockerWorkloadCluster best-effort deletes the workload Cluster;
// CAPI's cascading deletion removes the machines and lets CAPD garbage
// collect the machine and load balancer containers.
func uninstallDockerWorkloadCluster(ctx context.Context, cfg *rest.Config,
	clusterName string, namespace string) {
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return
	}

	_ = clientset.ResourceV1().RESTClient().
		Delete().
		AbsPath("/apis/cluster.x-k8s.io/v1beta1",
			"namespaces", namespace, "clusters", clusterName).
		Do(ctx).Error()
}

// waitForDockerClusterContainersGone waits for the cluster's containers
// (machine containers and the load balancer, identified by the kind labels
// CAPD stamps) to disappear, so a later run with the same cluster name does
// not fight stale state or an occupied host port.
func waitForDockerClusterContainersGone(ctx context.Context, clusterName string) {
	cli, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv,
		dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return
	}

	defer cli.Close() //nolint:errcheck // best-effort cleanup client

	listFilter := filters.NewArgs(
		filters.Arg("label", dockerLBLabelCluster+"="+clusterName),
	)

	deadline := time.Now().Add(dockerContainerCleanupTimeout)

	for time.Now().Before(deadline) {
		summaries, listErr := cli.ContainerList(ctx, dockercontainer.ListOptions{
			All:     true,
			Filters: listFilter,
		})
		if listErr == nil && len(summaries) == 0 {
			return
		}

		time.Sleep(dockerCleanupPollInterval)
	}
}

// ensureDockerKindNetwork mirrors kommodity's ensureKindNetwork for the test
// environment: create-if-missing, idempotent.
func ensureDockerKindNetwork(ctx context.Context) error {
	cli, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return fmt.Errorf("failed to create docker client: %w", err)
	}

	defer cli.Close() //nolint:errcheck // setup-only client

	_, err = cli.NetworkInspect(ctx, dockerKindNetworkName, dockernetwork.InspectOptions{})
	if err == nil {
		return nil
	}

	_, err = cli.NetworkCreate(ctx, dockerKindNetworkName, dockernetwork.CreateOptions{
		Driver: "bridge",
	})
	if err != nil {
		return fmt.Errorf("failed to create kind network: %w", err)
	}

	return nil
}

// startDockerKommodityContainer boots kommodity on the kind network with the
// docker socket mounted. CAPD controllers reach the docker daemon through
// the socket; the maintenance-API reconciler reaches node containers over the
// shared network.
func startDockerKommodityContainer(ctx context.Context) (tc.Container, *rest.Config, error) {
	kommodity, err := tc.GenericContainer(ctx, tc.GenericContainerRequest{
		Image:        "kommodity:latest",
		Networks:     []string{dockerKindNetworkName},
		ExposedPorts: []string{dockerKommodityAPIPort},
		Env: map[string]string{
			"KOMMODITY_DB_URI": "postgres://kommodity:kommodity@postgres:" +
				postgresDefaultPort + "/kommodity?sslmode=disable",
			"KOMMODITY_INSECURE_DISABLE_AUTHENTICATION": "true",
			"KOMMODITY_INFRASTRUCTURE_PROVIDERS":        dockerKommodityProviders,
			"KOMMODITY_KINE_URI":                        "unix:///tmp/kine.sock",
			// Local Docker clusters reach their nodes directly; the
			// Talos proxy would only be copied into the machine
			// containers' environment (CAPD copies the process proxy
			// env), where its loopback address does not exist.
			"KOMMODITY_TALOS_PROXY_ENABLED": "false",
		},
		HostConfigModifier: func(hostConfig *dockercontainer.HostConfig) {
			hostConfig.Binds = append(hostConfig.Binds, dockerSocketBind)
			// SELinux (podman machine) otherwise denies the in-process CAPD
			// controllers access to the mounted docker socket.
			hostConfig.SecurityOpt = append(hostConfig.SecurityOpt, "label=disable")
		},
		WaitingFor: wait.ForHTTP("/readyz").WithPort(dockerKommodityAPIPort).
			WithStartupTimeout(startupTimeout),
		Started: true,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to start kommodity container: %w", err)
	}

	kommodityHost, err := kommodity.Host(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get kommodity host: %w", err)
	}

	kommodityPort, err := kommodity.MappedPort(ctx, "5000")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get kommodity mapped port: %w", err)
	}

	cfg := &rest.Config{
		Host: "http://" + net.JoinHostPort(kommodityHost, kommodityPort.Port()),
	}

	return kommodity, cfg, nil
}

// WaitForDockerWorkloadClusterReady waits for the workload cluster API to
// answer, dialing the LB's host-published endpoint (annotation
// kommodity.io/docker-lb-host-endpoint on the DockerCluster) instead of the
// kubeconfig's LB container IP (unreachable from a macOS host; the podman
// VM's docker bridge IPs are not host-routed).
func WaitForDockerWorkloadClusterReady(ctx context.Context, cfg *rest.Config,
	clusterName string, namespace string, timeout time.Duration) error {
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	err = k8s_wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			hostEndpoint, err := dockerLBHostEndpoint(pollCtx, clientset, clusterName, namespace)
			if err != nil {
				return false, nil //nolint:nilerr // LB not ensured yet; expected poll retry
			}

			secret, err := clientset.CoreV1().Secrets(namespace).Get(
				pollCtx, clusterName+"-kubeconfig", metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, nil
			}

			if err != nil {
				return false, fmt.Errorf("failed to get workload kubeconfig secret: %w", err)
			}

			workloadCfg, err := clientcmd.RESTConfigFromKubeConfig(secret.Data["value"])
			if err != nil {
				return false, fmt.Errorf("failed to parse workload kubeconfig: %w", err)
			}

			workloadCfg.Host = "https://" + hostEndpoint
			workloadCfg.Timeout = workloadAPIRequestTimeout

			workloadClient, err := kubernetes.NewForConfig(workloadCfg)
			if err != nil {
				return false, fmt.Errorf("failed to create workload cluster client: %w", err)
			}

			result := workloadClient.Discovery().RESTClient().Get().AbsPath("/readyz").Do(pollCtx)

			resultErr := result.Error()
			if resultErr != nil {
				//nolint:nilerr // workload API not ready yet is an expected poll retry
				return false, nil
			}

			return true, nil
		})
	if err != nil {
		return fmt.Errorf("failed to wait for workload cluster readiness: %w", err)
	}

	return nil
}

// dockerLBHostEndpoint reads the LB's host-published endpoint annotation from
// the workload DockerCluster.
func dockerLBHostEndpoint(ctx context.Context, clientset *kubernetes.Clientset,
	clusterName string, namespace string) (string, error) {
	dockerCluster, err := clientset.ResourceV1().RESTClient().
		Get().
		AbsPath("/apis/infrastructure.cluster.x-k8s.io/v1beta1",
			"namespaces", namespace, "dockerclusters", clusterName).
		Do(ctx).Raw()
	if err != nil {
		return "", fmt.Errorf("failed to get DockerCluster %s: %w", clusterName, err)
	}

	var dockerClusterObj struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}

	err = json.Unmarshal(dockerCluster, &dockerClusterObj)
	if err != nil {
		return "", fmt.Errorf("failed to decode DockerCluster %s: %w", clusterName, err)
	}

	endpoint := dockerClusterObj.Metadata.Annotations["kommodity.io/docker-lb-host-endpoint"]
	if endpoint == "" {
		return "", errLBHostEndpointMissing
	}

	return endpoint, nil
}
