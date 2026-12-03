//nolint:testpackage // white-box tests exercise unexported docker LB reconciler internals
package reconciler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	infrav1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testDceClusterName = "test-dce-cluster"
	testDceLBIP        = "10.89.0.5"
)

// fakeLBEnsurer records the LB container ensure calls.
type fakeLBEnsurer struct {
	ensureCalls []ensureCall
	ensureIP    string
	ensureErr   error
}

type ensureCall struct {
	clusterName string
	hostPort    int
}

func (f *fakeLBEnsurer) EnsureLBContainer(_ context.Context,
	clusterName string, hostPort int) (string, error) {
	f.ensureCalls = append(f.ensureCalls, ensureCall{clusterName: clusterName, hostPort: hostPort})

	return f.ensureIP, f.ensureErr
}

func dceDockerCluster(host string, port int) *infrav1.DockerCluster {
	return &infrav1.DockerCluster{
		Name:      testDceClusterName,
		Namespace: defaultNamespace,
		Spec: infrav1.DockerClusterSpec{
			ControlPlaneEndpoint: infrav1.APIEndpoint{
				Host: host,
				Port: port,
			},
		},
	}
}

func newDceReconciler(t *testing.T, lbs LBEnsurer, objs ...client.Object) (*DockerClusterLBReconciler, *fakeLBEnsurer) {
	t.Helper()

	fakeLB := &fakeLBEnsurer{ensureIP: testDceLBIP}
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
			Namespace: defaultNamespace,
			Name:      testDceClusterName,
		},
	}

	return reconciler.Reconcile(context.Background(), request)
}

func dceFetchCluster(t *testing.T, reconciler *DockerClusterLBReconciler) *infrav1.DockerCluster {
	t.Helper()

	cluster := &infrav1.DockerCluster{}

	err := reconciler.Get(context.Background(),
		types.NamespacedName{Namespace: defaultNamespace, Name: testDceClusterName}, cluster)
	require.NoError(t, err, "fetching DockerCluster")

	return cluster
}

func TestDockerClusterLBReconcilerCreatesLBAndRecordsEndpoint(t *testing.T) {
	t.Parallel()

	reconciler, lbs := newDceReconciler(t, nil, dceDockerCluster("", 0))

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	require.Len(t, lbs.ensureCalls, 1)
	assert.Equal(t, testDceClusterName, lbs.ensureCalls[0].clusterName)
	assert.Equal(t, dockerLBContainerPort, lbs.ensureCalls[0].hostPort)

	cluster := dceFetchCluster(t, reconciler)
	assert.Equal(t, testDceLBIP, cluster.Spec.ControlPlaneEndpoint.Host)
	assert.Equal(t, dockerLBContainerPort, cluster.Spec.ControlPlaneEndpoint.Port)
}

func TestDockerClusterLBReconcilerKeepsPresetEndpoint(t *testing.T) {
	t.Parallel()

	reconciler, lbs := newDceReconciler(t, nil, dceDockerCluster("preset.example.com", 7443))

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	require.Len(t, lbs.ensureCalls, 1)
	assert.Equal(t, 7443, lbs.ensureCalls[0].hostPort)

	cluster := dceFetchCluster(t, reconciler)
	assert.Equal(t, "preset.example.com", cluster.Spec.ControlPlaneEndpoint.Host)
}

func TestDockerClusterLBReconcilerRequeuesWhenIPPending(t *testing.T) {
	t.Parallel()

	reconciler, _ := newDceReconciler(t, &fakeLBEnsurer{}, dceDockerCluster("", 0))

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, result)
}

func TestDockerClusterLBReconcilerIgnoresDeleted(t *testing.T) {
	t.Parallel()

	cluster := dceDockerCluster("", 0)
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

	reconciler, _ := newDceReconciler(t, &fakeLBEnsurer{ensureIP: testDceLBIP, ensureErr: ensureErr},
		dceDockerCluster("", 0))

	_, err := dceReconcile(reconciler)
	require.Error(t, err)
	assert.ErrorIs(t, err, ensureErr)
}
