package helpers

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	dockercontainer "github.com/docker/docker/api/types/container"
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

	// dockerLBHostEndpoint is the LB container's fixed published host port;
	// host processes reach the workload API through it.
	dockerLBHostEndpoint = "127.0.0.1:6443"

	// dockerTeardownTimeout bounds the kommodity container termination.
	dockerTeardownTimeout = 30 * time.Second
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

// Teardown terminates the test containers. CAPD machine containers are
// garbage collected with the release; leftovers on the kind network are
// acceptable test residue.
func (e DockerTestEnvironment) Teardown() {
	ctx, cancel := context.WithTimeout(context.Background(), dockerTeardownTimeout)
	defer cancel()

	_ = e.Kommodity.Terminate(ctx) // best-effort teardown
	_ = e.Postgres.Terminate(ctx)  // best-effort teardown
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
// answer, dialing the LB's fixed published host port instead of the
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

			workloadCfg.Host = "https://" + dockerLBHostEndpoint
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
