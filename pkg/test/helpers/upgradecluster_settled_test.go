package helpers_test

import (
	"fmt"
	"testing"

	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const settledObject = `{"kind": %q, "metadata": {"name": "test", "generation": 2}, "spec": {"replicas": 3},
"status": {"observedGeneration": 2, "replicas": 3, "upToDateReplicas": 3, "readyReplicas": 3, "conditions": [%s]}}`

func settledOwner(t *testing.T, kind string, condition string) unstructured.Unstructured {
	t.Helper()

	owner := unstructured.Unstructured{}
	require.NoError(t, owner.UnmarshalJSON(fmt.Appendf(nil, settledObject, kind, condition)))

	return owner
}

// A scheduler that is not ready leaves every machine up to date and ready.
func TestSettledNeedsHealthyControlPlaneComponents(t *testing.T) {
	t.Parallel()

	const (
		controlPlane = "TalosControlPlane"
		healthy      = `{"type": "ControlPlaneComponentsHealthy", "status": "True"}`
		unhealthy    = `{"type": "ControlPlaneComponentsHealthy", "status": "False"}`
	)

	require.NoError(t, helpers.OwnerSettled(settledOwner(t, controlPlane, healthy)))
	require.ErrorContains(t, helpers.OwnerSettled(settledOwner(t, controlPlane, unhealthy)), "not healthy")
	require.ErrorContains(t, helpers.OwnerSettled(settledOwner(t, controlPlane, "")), "not healthy")
	require.NoError(t, helpers.OwnerSettled(settledOwner(t, "MachineDeployment", "")))
}
