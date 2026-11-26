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
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

const (
	// dockerKindNetworkName matches the network upstream CAPD hardcodes
	// (DefaultNetwork = "kind") and kommodity's ensureKindNetwork creates.
	dockerKindNetworkName = "kind"

	// dockerSocketBind mounts the host docker daemon into kommodity so
	// in-process CAPD controllers can create machine containers.
	dockerSocketBind = "/var/run/docker.sock:/var/run/docker.sock"
	dockerKommodityAPIPort   = "5000/tcp"
	dockerKommodityProviders = "docker"
	dockerMachineRunningTimeout = 15 * time.Minute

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
}

// SetupDockerContainers boots the Docker-provider test environment. It
// reuses the host's existing "kind" network when present (kommodity itself
// ensures it on startup) and mounts the host docker socket into kommodity.
func SetupDockerContainers(t *testing.T) DockerTestEnvironment {
	t.Helper()

	ctx := context.Background()

	err := ensureDockerKindNetwork(ctx)
	require.NoError(t, err, "kind docker network must exist")

	kommodity, cfg, err := startDockerKommodityContainer(ctx)
	require.NoError(t, err)

	return DockerTestEnvironment{
		Kommodity:    kommodity,
		KommodityCfg: cfg,
	}
}

// Teardown terminates the kommodity container. CAPD machine containers are
// garbage collected with the release; leftovers on the kind network are
// acceptable test residue.
func (e DockerTestEnvironment) Teardown() {
	ctx, cancel := context.WithTimeout(context.Background(), dockerTeardownTimeout)
	defer cancel()

	_ = e.Kommodity.Terminate(ctx) // best-effort teardown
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
			"KOMMODITY_DB_URI": "postgres://kommodity:kommodity@localhost:" +
				postgresDefaultPort + "/kommodity?sslmode=disable",
			"KOMMODITY_INSECURE_DISABLE_AUTHENTICATION": "true",
			"KOMMODITY_INFRASTRUCTURE_PROVIDERS":        dockerKommodityProviders,
			"KOMMODITY_KINE_URI":                        "unix:///tmp/kine.sock",
		},
		HostConfigModifier: func(hostConfig *dockercontainer.HostConfig) {
			hostConfig.Binds = append(hostConfig.Binds, dockerSocketBind)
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

// WaitForDockerMachinesRunning waits until every Machine of the release
// reports phase Running.
func WaitForDockerMachinesRunning(t *testing.T, cfg *rest.Config, releaseName string) {
	t.Helper()

	err := WaitForK8sResourceCreation(cfg,
		"", releaseName, "cluster.x-k8s.io", "v1beta1", "machines",
		"status.phase", "Running", dockerMachineRunningTimeout, 1)
	require.NoError(t, err)
}
