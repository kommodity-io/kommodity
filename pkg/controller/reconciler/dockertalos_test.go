//nolint:testpackage // white-box tests exercise unexported docker-talos reconciler internals
package reconciler

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	infrav1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testDtNamespace   = "default"
	testDtMachineName = "test-cp-abc12"
	testDtClusterName = "test-cluster"
	testDtConfig      = "version: v1alpha1\nmachine:\n  type: controlplane\n"
)

// Test-scoped static errors for the fake maintenance client.
var (
	errTestProbeRefused = errors.New("connection refused")
	errTestApplyFailed  = errors.New("apply exploded")
)

// fakeMaintenanceClient records calls at the docker-talos apply seam.
type fakeMaintenanceClient struct {
	probeErr error
	applyErr error

	probedAuth   bool
	authProbeErr error
	probed       bool
	applied      bool
	appliedCfg   []byte
}

func (f *fakeMaintenanceClient) Probe(_ context.Context, _ string, _ string) error {
	f.probed = true

	return f.probeErr
}

func (f *fakeMaintenanceClient) ProbeAuthenticated(
	_ context.Context, _ string, _ string, _ []byte) error {
	f.probedAuth = true

	return f.authProbeErr
}

func (f *fakeMaintenanceClient) Apply(_ context.Context, _ string, _ string, config []byte) error {
	f.applied = true
	f.appliedCfg = config

	return f.applyErr
}

// fakeIPFinder returns a fixed IP for any container.
type fakeIPFinder struct {
	containerIP string
}

func (f fakeIPFinder) ContainerIP(_ context.Context, _ string) (string, error) {
	return f.containerIP, nil
}

func dtScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()

	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, clusterv1.AddToScheme, infrav1.AddToScheme,
	} {
		err := add(scheme)
		require.NoError(t, err, "adding to scheme")
	}

	return scheme
}

func dtBootstrapSecret() *corev1.Secret {
	return &corev1.Secret{
		Namespace: testDtNamespace,
		Name:      testDtMachineName + "-bootstrap-data",
		Data: map[string][]byte{
			"value": []byte(testDtConfig),
		},
	}
}

func dtTalosConfigSecret() *corev1.Secret {
	return &corev1.Secret{
		Namespace: testDtNamespace,
		Name:      testDtClusterName + "-talosconfig",
		Data: map[string][]byte{
			"talosconfig": []byte("kind: talosconfig"),
		},
	}
}

func dtDockerMachine() *infrav1.DockerMachine {
	return &infrav1.DockerMachine{
		Namespace: testDtNamespace,
		Name:      testDtMachineName,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Machine",
			Name:       testDtMachineName,
			Controller: new(true),
		}},
	}
}

func dtMachine() *clusterv1.Machine {
	return &clusterv1.Machine{
		Namespace: testDtNamespace,
		Name:      testDtMachineName,
		Labels: map[string]string{
			clusterv1.ClusterNameLabel: testDtClusterName,
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: new(testDtMachineName + "-bootstrap-data"),
			},
		},
	}
}

func dtCluster() *clusterv1.Cluster {
	return &clusterv1.Cluster{
		Namespace: testDtNamespace,
		Name:      testDtClusterName,
		Status: clusterv1.ClusterStatus{
			InfrastructureReady: true,
		},
	}
}

func newDtReconciler(t *testing.T, objs ...client.Object) (*DockerTalosReconciler, *fakeMaintenanceClient) {
	t.Helper()

	fakeClient := fake.NewClientBuilder().WithScheme(dtScheme(t)).
		WithStatusSubresource(&infrav1.DockerMachine{}).
		WithObjects(objs...).Build()
	maintenanceClient := &fakeMaintenanceClient{}

	reconciler := &DockerTalosReconciler{
		Client: fakeClient,
		IPs:    fakeIPFinder{containerIP: "10.89.1.5"},
		Talos:  maintenanceClient,
	}

	return reconciler, maintenanceClient
}

func dtReconcile(reconciler *DockerTalosReconciler) (ctrl.Result, error) {
	return reconciler.Reconcile(context.Background(), ctrl.Request{
		Namespace: testDtNamespace, Name: testDtMachineName,
	})
}

func dtFetchDockerMachine(t *testing.T, reconciler *DockerTalosReconciler) *infrav1.DockerMachine {
	t.Helper()

	fetched := &infrav1.DockerMachine{}

	err := reconciler.Get(context.Background(),
		types.NamespacedName{Namespace: testDtNamespace, Name: testDtMachineName}, fetched)
	require.NoError(t, err)

	return fetched
}

func dtCondition(dockerMachine *infrav1.DockerMachine, condType string) *clusterv1.Condition {
	for i := range dockerMachine.Status.Conditions {
		if dockerMachine.Status.Conditions[i].Type == clusterv1.ConditionType(condType) {
			return &dockerMachine.Status.Conditions[i]
		}
	}

	return nil
}

func TestDockerTalosReconcilerAppliesConfigAndUnblocksCAPD(t *testing.T) {
	t.Parallel()

	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), dtMachine(), dtCluster(), dtBootstrapSecret())

	_, err := dtReconcile(reconciler)
	require.NoError(t, err)

	// Config applied via maintenance API.
	assert.True(t, maintenanceClient.applied)
	assert.Equal(t, []byte(testDtConfig), maintenanceClient.appliedCfg)

	fetched := dtFetchDockerMachine(t, reconciler)

	// Hash annotation recorded.
	assert.Equal(t, configSHA([]byte(testDtConfig)),
		fetched.Annotations[DockerTalosAppliedConfigSHAAnnotation])

	// CAPD unblocked: bootstrapped flips so CAPD skips its cloud-init
	// exec; providerID lets the CAPI machine controller publish Machine
	// addresses, and the adoption status unblocks it.
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	assert.True(t, fetched.Spec.Bootstrapped)
	require.NotNil(t, fetched.Spec.ProviderID)
	assert.Equal(t, "docker:////"+testDtMachineName, *fetched.Spec.ProviderID)
	assert.True(t, fetched.Status.Ready, "DockerMachine must be Ready after adoption")

	readyCond := dtCondition(fetched, dockerReadyCondition)
	require.NotNil(t, readyCond, "Ready condition expected")
	assert.Equal(t, corev1.ConditionTrue, readyCond.Status)

	execCond := dtCondition(fetched, dockerBootstrapExecCondition)
	require.NotNil(t, execCond, "BootstrapExecSucceeded condition expected")
	assert.Equal(t, corev1.ConditionTrue, execCond.Status)

	// Condition reflects success.
	condition := dtCondition(fetched, DockerTalosConfigAppliedCondition)
	require.NotNil(t, condition, "TalosConfigApplied condition expected")
	assert.Equal(t, corev1.ConditionTrue, condition.Status)
}

func TestDockerTalosReconcilerSkipsWhenHashMatches(t *testing.T) {
	t.Parallel()

	adopted := dtDockerMachine()
	adopted.Annotations = map[string]string{
		DockerTalosAppliedConfigSHAAnnotation: configSHA([]byte(testDtConfig)),
	}
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	adopted.Spec.Bootstrapped = true

	reconciler, maintenanceClient := newDtReconciler(t,
		adopted, dtMachine(), dtCluster(), dtBootstrapSecret())

	_, err := dtReconcile(reconciler)
	require.NoError(t, err)

	assert.False(t, maintenanceClient.applied, "apply must be skipped for unchanged config")
}

func TestDockerTalosReconcilerSkipsAdoptedNode(t *testing.T) {
	t.Parallel()

	// Hash annotation present but differs (crash between apply and patch, or
	// config changed): probe answers (node adopted), re-apply must happen
	// only if hash differs; same hash + adopted node = skip.
	adopted := dtDockerMachine()
	adopted.Annotations = map[string]string{
		DockerTalosAppliedConfigSHAAnnotation: configSHA([]byte("different-config")),
	}

	reconciler, maintenanceClient := newDtReconciler(t,
		adopted, dtMachine(), dtCluster(), dtBootstrapSecret())
	reconciler.Talos = &fakeMaintenanceClient{probeErr: errTestProbeRefused}

	_, err := dtReconcile(reconciler)
	require.NoError(t, err)

	// Node no longer answers maintenance API (already adopted): apply skipped.
	assert.False(t, maintenanceClient.applied)
}

func TestDockerTalosReconcilerWaitsForMaintenanceAPI(t *testing.T) {
	t.Parallel()

	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), dtMachine(), dtCluster(), dtBootstrapSecret())
	maintenanceClient.probeErr = errTestProbeRefused

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.False(t, maintenanceClient.applied)

	fetched := dtFetchDockerMachine(t, reconciler)
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	assert.False(t, fetched.Spec.Bootstrapped)

	// Requeue with fixed backoff.
	assert.Equal(t, dockerTalosRequeueAfter, result.RequeueAfter)

	// Condition states waiting.
	condition := dtCondition(fetched, DockerTalosConfigAppliedCondition)
	require.NotNil(t, condition)
	assert.Equal(t, corev1.ConditionFalse, condition.Status)
	assert.Equal(t, "WaitingForMaintenanceAPI", condition.Reason)
}

func TestDockerTalosReconcilerRecoversAdoptionAfterUnrecordedApply(t *testing.T) {
	t.Parallel()

	// Apply succeeded, then the process crashed before recording the hash
	// annotation: the node left maintenance mode (insecure probe fails)
	// but answers the cluster's talosconfig. The next reconcile must
	// complete the adoption without re-applying.
	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), dtMachine(), dtCluster(),
		dtBootstrapSecret(), dtTalosConfigSecret())
	maintenanceClient.probeErr = errTestProbeRefused

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)

	assert.True(t, maintenanceClient.probedAuth, "recovery must probe with the cluster talosconfig")
	assert.False(t, maintenanceClient.applied, "recovery must not re-apply")

	fetched := dtFetchDockerMachine(t, reconciler)
	assert.Equal(t, configSHA([]byte(testDtConfig)),
		fetched.Annotations[DockerTalosAppliedConfigSHAAnnotation])
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	assert.True(t, fetched.Spec.Bootstrapped, "recovery must complete the adoption")
	assert.True(t, fetched.Status.Ready)
	assert.NotZero(t, result.RequeueAfter)
}

func TestDockerTalosReconcilerWaitsWhenNodeUnreachableOnBothProbes(t *testing.T) {
	t.Parallel()

	// Node answers neither probe (still booting): wait, don't recover.
	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), dtMachine(), dtCluster(),
		dtBootstrapSecret(), dtTalosConfigSecret())
	maintenanceClient.probeErr = errTestProbeRefused
	maintenanceClient.authProbeErr = errTestProbeRefused

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)

	assert.False(t, maintenanceClient.applied)
	assert.Equal(t, dockerTalosRequeueAfter, result.RequeueAfter)

	fetched := dtFetchDockerMachine(t, reconciler)
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	assert.False(t, fetched.Spec.Bootstrapped)

	condition := dtCondition(fetched, DockerTalosConfigAppliedCondition)
	require.NotNil(t, condition)
	assert.Equal(t, "WaitingForMaintenanceAPI", condition.Reason)
}

func TestDockerTalosReconcilerSkipsPausedCluster(t *testing.T) {
	t.Parallel()

	pausedCluster := dtCluster()
	pausedCluster.Spec.Paused = true

	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), dtMachine(), pausedCluster, dtBootstrapSecret())

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.False(t, maintenanceClient.applied, "paused cluster must not apply config")
	assert.Equal(t, dockerTalosRequeueAfter, result.RequeueAfter)

	fetched := dtFetchDockerMachine(t, reconciler)
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	assert.False(t, fetched.Spec.Bootstrapped, "paused cluster must not flip bootstrapped")
}

func TestDockerTalosReconcilerApplyFailureSetsCondition(t *testing.T) {
	t.Parallel()

	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), dtMachine(), dtCluster(), dtBootstrapSecret())
	maintenanceClient.applyErr = errTestApplyFailed

	_, err := dtReconcile(reconciler)
	require.ErrorIs(t, err, errTestApplyFailed)

	fetched := dtFetchDockerMachine(t, reconciler)
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	assert.False(t, fetched.Spec.Bootstrapped, "bootstrapped must not flip on failed apply")

	condition := dtCondition(fetched, DockerTalosConfigAppliedCondition)
	require.NotNil(t, condition)
	assert.Equal(t, corev1.ConditionFalse, condition.Status)
	assert.Equal(t, "ApplyFailed", condition.Reason)
}

func TestDockerTalosReconcilerHealsDegradedAppliedCondition(t *testing.T) {
	t.Parallel()

	// Fully adopted machine whose TalosConfigApplied condition a
	// stale-cache write flipped back to waiting: the next reconcile must
	// heal it without re-applying.
	adopted := dtDockerMachine()
	adopted.Annotations = map[string]string{
		DockerTalosAppliedConfigSHAAnnotation: configSHA([]byte(testDtConfig)),
	}
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	adopted.Spec.Bootstrapped = true
	adopted.Status.Conditions = clusterv1.Conditions{
		{Type: DockerTalosConfigAppliedCondition, Status: corev1.ConditionFalse, Reason: "WaitingForMaintenanceAPI"},
	}

	reconciler, maintenanceClient := newDtReconciler(t,
		adopted, dtMachine(), dtCluster(), dtBootstrapSecret())

	_, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.False(t, maintenanceClient.applied, "no re-apply for adopted machine")

	fetched := dtFetchDockerMachine(t, reconciler)
	appliedCond := dtCondition(fetched, DockerTalosConfigAppliedCondition)
	require.NotNil(t, appliedCond)
	assert.Equal(t, corev1.ConditionTrue, appliedCond.Status)
}

func TestDockerTalosReconcilerWaitsForBootstrapData(t *testing.T) {
	t.Parallel()

	// Machine exists but bootstrap secret not yet created by CABPT.
	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), dtMachine(), dtCluster())

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.False(t, maintenanceClient.applied)
	assert.Equal(t, dockerTalosRequeueAfter, result.RequeueAfter)
}

func TestDockerTalosReconcilerWaitsForDataSecretName(t *testing.T) {
	t.Parallel()

	owner := dtMachine()
	owner.Spec.Bootstrap.DataSecretName = nil

	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), owner, dtCluster())

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.False(t, maintenanceClient.applied)
	assert.Equal(t, dockerTalosRequeueAfter, result.RequeueAfter)
}

func TestDockerTalosReconcilerIgnoresDeleted(t *testing.T) {
	t.Parallel()

	deleting := dtDockerMachine()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"dockermachine.infrastructure.cluster.x-k8s.io"}

	reconciler, maintenanceClient := newDtReconciler(t,
		deleting, dtMachine(), dtCluster(), dtBootstrapSecret())

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.False(t, maintenanceClient.applied)
	assert.Zero(t, result)
}

func TestDockerTalosReconcilerIgnoresMissingOwnerMachine(t *testing.T) {
	t.Parallel()

	// DockerMachine without Machine owner: nothing to do (not CAPI-owned).
	orphan := dtDockerMachine()
	orphan.OwnerReferences = nil

	reconciler, maintenanceClient := newDtReconciler(t,
		orphan, dtCluster(), dtBootstrapSecret())

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.False(t, maintenanceClient.applied)
	assert.Zero(t, result)
}

func TestDockerTalosReconcilerRequeuesMissingMachine(t *testing.T) {
	t.Parallel()

	// Owner reference points at a Machine that does not exist yet:
	// requeue, it settles when the Machine lands.
	reconciler, maintenanceClient := newDtReconciler(t,
		dtDockerMachine(), dtCluster(), dtBootstrapSecret())

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.False(t, maintenanceClient.applied)
	assert.Equal(t, dockerTalosRequeueAfter, result.RequeueAfter)
}

func TestDockerTalosReconcilerContainerMissingRequeues(t *testing.T) {
	t.Parallel()

	// Container not created by CAPD yet: no IP, requeue.
	reconciler := &DockerTalosReconciler{
		Client: fake.NewClientBuilder().WithScheme(dtScheme(t)).
			WithStatusSubresource(&infrav1.DockerMachine{}).
			WithObjects(dtDockerMachine(), dtMachine(), dtCluster(), dtBootstrapSecret()).Build(),
		IPs:   fakeIPFinder{containerIP: ""},
		Talos: &fakeMaintenanceClient{},
	}

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, dockerTalosRequeueAfter, result.RequeueAfter)
}

func TestDockerTalosReconcilerMissingObjectNoop(t *testing.T) {
	t.Parallel()

	reconciler, _ := newDtReconciler(t)

	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		Namespace: testDtNamespace, Name: "nope",
	})
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestDockerTalosReconcilerWaitsForLBConfigBeforeBootstrap(t *testing.T) {
	t.Parallel()

	dockerMachine := dtDockerMachine()
	dockerMachine.Labels = map[string]string{clusterv1.MachineControlPlaneLabel: ""}

	reconciler, _ := newDtReconciler(t,
		dockerMachine, dtMachine(), dtCluster(), dtBootstrapSecret())

	result, err := dtReconcile(reconciler)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, result)

	fetched := dtFetchDockerMachine(t, reconciler)
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	assert.False(t, fetched.Spec.Bootstrapped, "bootstrapped must wait for LB configuration")
}
