//nolint:testpackage // white-box tests exercise unexported docker LB reconciler internals
package reconciler

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	infrav1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testDceClusterName = "test-dce-cluster"
	testDceLBIP        = "10.89.0.5"
	testDceLBHostPort  = 49152
)

// fakeLBEnsurer records the LB container ensure calls.
type fakeLBEnsurer struct {
	ensureCalls []ensureCall
	ensureState LBState
	ensureErr   error
}

type ensureCall struct {
	clusterName  string
	frontendPort int
	hostPort     int
}

func (f *fakeLBEnsurer) EnsureLBContainer(_ context.Context,
	clusterName string, frontendPort int, hostPort int) (LBState, error) {
	f.ensureCalls = append(f.ensureCalls, ensureCall{
		clusterName:  clusterName,
		frontendPort: frontendPort,
		hostPort:     hostPort,
	})

	if f.ensureErr != nil {
		return LBState{}, f.ensureErr
	}

	if f.ensureState.HostPort == 0 {
		return LBState{NetworkIP: f.ensureState.NetworkIP}, f.ensureErr
	}

	return f.ensureState, f.ensureErr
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

	fakeLB := &fakeLBEnsurer{ensureState: LBState{NetworkIP: testDceLBIP, HostPort: testDceLBHostPort}}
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
	assert.Equal(t, dockerLBDefaultFrontendPort, lbs.ensureCalls[0].frontendPort)
	// No preset endpoint: docker assigns the host port.
	assert.Equal(t, 0, lbs.ensureCalls[0].hostPort)

	cluster := dceFetchCluster(t, reconciler)
	assert.Equal(t, testDceLBIP, cluster.Spec.ControlPlaneEndpoint.Host)
	assert.Equal(t, dockerLBDefaultFrontendPort, cluster.Spec.ControlPlaneEndpoint.Port)
	assert.Equal(t, "127.0.0.1:"+strconv.Itoa(testDceLBHostPort),
		cluster.Annotations[DockerLBHostEndpointAnnotation])
}

func TestDockerClusterLBReconcilerKeepsPresetEndpoint(t *testing.T) {
	t.Parallel()

	reconciler, lbs := newDceReconciler(t, nil, dceDockerCluster("preset.example.com", 7443))

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	require.Len(t, lbs.ensureCalls, 1)
	// Preset endpoint: the frontend port is published on the same host port.
	assert.Equal(t, 7443, lbs.ensureCalls[0].frontendPort)
	assert.Equal(t, 7443, lbs.ensureCalls[0].hostPort)

	cluster := dceFetchCluster(t, reconciler)
	assert.Equal(t, "preset.example.com", cluster.Spec.ControlPlaneEndpoint.Host)
}

func TestDockerClusterLBReconcilerKeepsDynamicModeAfterRecording(t *testing.T) {
	t.Parallel()

	// After the first dynamic reconcile recorded the endpoint (host from
	// us + our annotation), the cluster must stay in dynamic mode instead
	// of misreading the recorded host as a preset endpoint and pinning
	// the LB to a fixed host port.
	cluster := dceDockerCluster(testDceLBIP, dockerLBDefaultFrontendPort)
	cluster.Annotations = map[string]string{
		DockerLBHostEndpointAnnotation: "127.0.0.1:" + strconv.Itoa(testDceLBHostPort),
	}

	reconciler, lbs := newDceReconciler(t, nil, cluster)

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	require.Len(t, lbs.ensureCalls, 1)
	assert.Equal(t, 0, lbs.ensureCalls[0].hostPort)
}

func TestDockerClusterLBReconcilerSkipsPausedCluster(t *testing.T) {
	t.Parallel()

	cluster := dceDockerCluster("", 0)
	cluster.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: clusterv1.GroupVersion.String(),
		Kind:       "Cluster",
		Name:       "paused-cluster",
	}}
	pausedCluster := &clusterv1.Cluster{
		Namespace: defaultNamespace,
		Name:      "paused-cluster",
		Spec:      clusterv1.ClusterSpec{Paused: true},
	}

	reconciler, lbs := newDceReconciler(t, nil, cluster, pausedCluster)

	result, err := dceReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, result)
	assert.Empty(t, lbs.ensureCalls, "paused cluster must not touch the LB container")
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

	reconciler, _ := newDceReconciler(t, &fakeLBEnsurer{ensureErr: ensureErr},
		dceDockerCluster("", 0))

	_, err := dceReconcile(reconciler)
	require.Error(t, err)
	assert.ErrorIs(t, err, ensureErr)
}
