package helpers

import (
	"context"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// CleanupHetznerClusterResourcesWithClient exposes the client-injected cleanup
// for tests that point the hcloud client at a fake API server.
func CleanupHetznerClusterResourcesWithClient(
	ctx context.Context,
	client *hcloud.Client,
	clusterName string,
) {
	cleanupHetznerClusterResources(ctx, client, clusterName)
}

// SweepHetznerRunWithClient exposes the sweep with a client and short times.
func SweepHetznerRunWithClient(
	ctx context.Context,
	client *hcloud.Client,
	run HetznerRun,
	interval time.Duration,
	timeout time.Duration,
) error {
	return sweepHetznerRun(ctx, client, run, interval, timeout)
}

// ResetHetznerServerWithClient exposes the reset with a client.
func ResetHetznerServerWithClient(
	ctx context.Context,
	client *hcloud.Client,
	clusterName string,
	serverID int64,
) error {
	return resetHetznerServer(ctx, client, clusterName, serverID)
}

// Redact exposes what is removed from a saved object.
func Redact(object map[string]any) {
	redact(object)
}

// Record exposes adding a probe at a given time.
func (a *Availability) Record(now time.Time, err error) {
	a.record(now, err)
}

// ObserveObjects exposes the conversion of a Machine and its Node.
func ObserveObjects(machine unstructured.Unstructured, node corev1.Node) NodeObservation {
	observation := observeMachine(machine)
	observeNode(&observation, node)

	return observation
}

// OwnerSettled exposes the check of a control plane or MachineDeployment.
func OwnerSettled(owner unstructured.Unstructured) error {
	return ownerSettled(owner)
}
