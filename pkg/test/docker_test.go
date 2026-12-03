package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/require"
)

const (
	dockerNamespace        = "default"
	dockerClusterName      = "docker-test"
	dockerMachineWaitTime  = 30 * time.Minute
	dockerWorkloadWaitTime = 15 * time.Minute
)

// TestDockerClusterFullFlow verifies the Docker provider end to end: the
// chart installs with default values (Docker provider), kommodity applies
// the CABPT machine configuration to the Talos container over the
// maintenance API, upstream CAPD publishes addresses and the providerID,
// the control plane Machine reaches phase Running, and the workload cluster
// API answers behind the load balancer.
// Runs in CI via the release workflow's test matrix (suite "docker"); can
// also be run locally with make run-docker-integration-test.
func TestDockerClusterFullFlow(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	env := helpers.SetupDockerContainers(t)
	env.ClusterName = dockerClusterName

	env.Namespace = dockerNamespace
	defer env.Teardown()

	helpers.InstallKommodityClusterChartDocker(t, env.KommodityCfg, dockerClusterName, dockerNamespace)

	// Machine reaches Running only after the maintenance-apply reconciler
	// unblocked upstream CAPD (addresses + providerID published).
	err := helpers.WaitForK8sResourceCreation(env.KommodityCfg,
		dockerNamespace, dockerClusterName+"-controlplane",
		"cluster.x-k8s.io", "v1beta1", "machines",
		"status.phase", "Running", dockerMachineWaitTime, 1)
	require.NoError(t, err)

	// Talos bootstraps etcd and the API server behind the CAPD load
	// balancer; the host dials the LB's fixed published port.
	err = helpers.WaitForDockerWorkloadClusterReady(ctx, env.KommodityCfg,
		dockerClusterName, dockerNamespace, dockerWorkloadWaitTime)
	require.NoError(t, err)
}
