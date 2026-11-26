//nolint:testpackage // white-box tests exercise unexported docker LB reconciler internals
package reconciler

import (
	"context"
	"testing"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	infrav1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testDceClusterName = "test-dce-cluster"

// fakeLBEnsurer records the LB container ensure calls.
type fakeLBEnsurer struct {
	ensureCalls []ensureCall
	ensureErr   error
}

type ensureCall struct {
	clusterName string
	hostPort    int
}

func (f *fakeLBEnsurer) EnsureLBContainer(_ context.Context, clusterName string, hostPort int) error {
	f.ensureCalls = append(f.ensureCalls, ensureCall{clusterName: clusterName, hostPort: hostPort})

	return f.ensureErr
}

func dceDockerCluster(port int) *infrav1.DockerCluster {
	return &infrav1.DockerCluster{
		Name:      testDceClusterName,
		Namespace: "default",
		Spec: infrav1.DockerClusterSpec{
			ControlPlaneEndpoint: infrav1.APIEndpoint{
				Host: "127.0.0.1",
				Port: port,
			},
		},
	}
}

func newDceReconciler(t *testing.T, lbs LBEnsurer, objs ...client.Object) (*DockerClusterLBReconciler, *fakeLBEnsurer) {
	t.Helper()

	fakeLB := &fakeLBEnsurer{}
	if lbs == nil {
		lbs = fakeLB
	}

	reconciler := &DockerClusterLBReconciler{
		Client: fake.NewClientBuilder().WithScheme(dtScheme(t)).WithObjects(objs...).Build(),
		LBs:    lbs,
	}

	return reconciler, fakeLB
}

func dceReconcile(
	reconciler *DockerClusterLBReconciler,
) (ctrl.Result, error) {
	request := ctrl.Request{
		NamespacedName: types.NamespacedName{ //nolint:modernize // keyed literal satisfies govet composites
			Namespace: "default",
			Name:      testDceClusterName,
		},
	}

	return reconciler.Reconcile(context.Background(), request)
}

func TestDockerClusterLBReconcilerCreatesLBWithEndpointPort(t *testing.T) {
	t.Parallel()

	reconciler, lbs := newDceReconciler(t, nil, dceDockerCluster(6443))

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	require.Len(t, lbs.ensureCalls, 1)
	assert.Equal(t, testDceClusterName, lbs.ensureCalls[0].clusterName)
	assert.Equal(t, 6443, lbs.ensureCalls[0].hostPort)
}

func TestDockerClusterLBReconcilerRequeuesWhenPortUnset(t *testing.T) {
	t.Parallel()

	reconciler, lbs := newDceReconciler(t, nil, dceDockerCluster(0))

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, result)
	assert.Empty(t, lbs.ensureCalls)
}

func TestDockerClusterLBReconcilerIgnoresDeleted(t *testing.T) {
	t.Parallel()

	cluster := dceDockerCluster(6443)
	deletionTime := metav1.Now()
	cluster.DeletionTimestamp = &deletionTime
	cluster.Finalizers = []string{"test.kommodity.io/deletion"}

	reconciler, lbs := newDceReconciler(t, nil, cluster)

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.Empty(t, lbs.ensureCalls)
}

func TestDockerClusterLBReconcilerPropagatesEnsureError(t *testing.T) {
	t.Parallel()

	ensureErr := assert.AnError

	reconciler, _ := newDceReconciler(t, &fakeLBEnsurer{ensureErr: ensureErr}, dceDockerCluster(6443))

	_, err := dceReconcile(reconciler)
	require.Error(t, err)
	assert.ErrorIs(t, err, ensureErr)
}
