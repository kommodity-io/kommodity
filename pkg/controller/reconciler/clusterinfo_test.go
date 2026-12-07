//nolint:testpackage // white-box tests exercise unexported reconciler internals
package reconciler

import (
	"context"
	"encoding/base64"
	"testing"

	kommodityv1alpha1 "github.com/kommodity-io/kommodity/pkg/apis/kommodity/v1alpha1"
	"github.com/kommodity-io/kommodity/pkg/ui/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	taloscontrolplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
)

const (
	testClusterInfoNamespace = "default"
	testInfoClusterName      = "cluster-4f8b2c"
	testContextName          = "admin"
	testClientCertData       = "CLIENT-CERTIFICATE-DATA"
	testClientKeyData        = "CLIENT-KEY-DATA"
	testTokenData            = "TOKEN-DATA"
	testCAPem                = "-----BEGIN CERTIFICATE-----\ntest-ca\n-----END CERTIFICATE-----"
	testAPIServer            = "https://192.0.2.10:6443"
	testAudience             = "00000000-1111-2222-3333-444444444444"
	testK8sVer               = "v1.36.6"
)

// testMachineConfig is a minimal valid Talos machine config carrying the OIDC
// audience in the apiserver extraArgs.
const testMachineConfig = `version: v1alpha1
machine:
  type: controlplane
  kubelet: {}
cluster:
  controlPlane:
    endpoint: https://apitest:6443
  network:
    cni:
      name: none
  apiServer:
    extraArgs:
      oidc-issuer-url: https://issuer.example
      oidc-client-id: ` + testAudience + `
`

func clusterInfoScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()

	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, clusterv1.AddToScheme, kommodityv1alpha1.AddToScheme,
		taloscontrolplanev1.AddToScheme,
	} {
		err := add(scheme)
		if err != nil {
			t.Fatalf("adding to scheme: %v", err)
		}
	}

	return scheme
}

// testKubeconfig builds a kubeconfig whose cluster entry carries the test
// facts and whose user entry carries credential material the ClusterInfo must
// never expose.
func testKubeconfig(t *testing.T) []byte {
	t.Helper()

	cfg := clientcmdapi.NewConfig()
	cfg.CurrentContext = testContextName
	cfg.Clusters[testContextName] = &clientcmdapi.Cluster{
		Server:                   testAPIServer,
		CertificateAuthorityData: []byte(testCAPem),
	}
	cfg.Contexts[testContextName] = &clientcmdapi.Context{Cluster: testContextName}
	cfg.AuthInfos[testContextName] = &clientcmdapi.AuthInfo{
		ClientCertificateData: []byte(testClientCertData),
		ClientKeyData:         []byte(testClientKeyData),
		Token:                 testTokenData,
	}

	data, err := clientcmd.Write(*cfg)
	require.NoError(t, err, "failed to write test kubeconfig")

	return data
}

func kubeconfigSecret(kubeconfig []byte) *corev1.Secret {
	meta := metav1.ObjectMeta{
		Name:      testInfoClusterName + "-kubeconfig",
		Namespace: testClusterInfoNamespace,
	}

	return &corev1.Secret{
		ObjectMeta: meta,
		Data:       map[string][]byte{"value": kubeconfig},
	}
}

func machineConfigSecret() *corev1.Secret {
	meta := metav1.ObjectMeta{
		Name:      testInfoClusterName + "-controlplane-0-bootstrap-data",
		Namespace: testClusterInfoNamespace,
		Labels: map[string]string{
			api.ClusterNameLabel: testInfoClusterName,
		},
	}

	return &corev1.Secret{
		ObjectMeta: meta,
		Data:       map[string][]byte{"value": []byte(testMachineConfig)},
	}
}

func controlPlane() *taloscontrolplanev1.TalosControlPlane {
	meta := metav1.ObjectMeta{
		Name:      testInfoClusterName + "-cp",
		Namespace: testClusterInfoNamespace,
		Labels: map[string]string{
			api.ClusterNameLabel: testInfoClusterName,
		},
	}

	return &taloscontrolplanev1.TalosControlPlane{
		ObjectMeta: meta,
		Spec: taloscontrolplanev1.TalosControlPlaneSpec{
			Version: testK8sVer,
		},
	}
}

func buildClusterInfoReconciler(t *testing.T, objs ...client.Object) *ClusterInfoReconciler {
	t.Helper()

	fakeClient := fake.NewClientBuilder().
		WithScheme(clusterInfoScheme(t)).
		WithStatusSubresource(&kommodityv1alpha1.ClusterInfo{}).
		WithObjects(objs...).
		Build()

	return &ClusterInfoReconciler{Client: fakeClient}
}

func testCluster() *clusterv1.Cluster {
	meta := metav1.ObjectMeta{
		Name:       testInfoClusterName,
		Namespace:  testClusterInfoNamespace,
		UID:        types.UID("cluster-uid-4f8b2c"),
		Generation: 42,
	}

	return &clusterv1.Cluster{ObjectMeta: meta}
}

func testClusterInfoRequest() ctrl.Request {
	requestKey := client.ObjectKey{
		Namespace: testClusterInfoNamespace,
		Name:      testInfoClusterName,
	}

	return ctrl.Request{NamespacedName: requestKey}
}

func TestClusterInfoReconciler_WritesFactsAndOwnerReference(t *testing.T) {
	t.Parallel()

	rec := buildClusterInfoReconciler(t,
		testCluster(),
		kubeconfigSecret(testKubeconfig(t)),
		machineConfigSecret(),
		controlPlane(),
	)

	result, err := rec.Reconcile(context.Background(), testClusterInfoRequest())
	require.NoError(t, err, "reconcile must succeed")
	require.Zero(t, result.RequeueAfter, "a fully-seeded cluster must not requeue")

	info := &kommodityv1alpha1.ClusterInfo{}
	fetchErr := rec.Get(context.Background(), client.ObjectKey{
		Namespace: testClusterInfoNamespace, Name: testInfoClusterName,
	}, info)
	require.NoError(t, fetchErr, "the ClusterInfo must exist")

	assert.Equal(t, testAPIServer, info.Status.APIServer, "apiServer must come from the kubeconfig")
	assert.Equal(t, testCAPem, info.Status.CACertificate, "the CA PEM must come from the kubeconfig")
	assert.Equal(t, testAudience, info.Status.OIDCAudience, "the audience must come from the machine config")
	assert.Equal(t, testK8sVer, info.Status.KubernetesVersion, "the version must come from the control plane")
	assert.Equal(t, int64(42), info.Status.ObservedGeneration,
		"observedGeneration must mirror the Cluster's generation")
	require.Len(t, info.Status.Conditions, 1, "exactly one condition")
	assert.Equal(t, metav1.ConditionTrue, info.Status.Conditions[0].Status, "facts must be ready")

	require.Len(t, info.OwnerReferences, 1, "the ClusterInfo must own-reference the Cluster")
	assert.Equal(t, clusterKind, info.OwnerReferences[0].Kind)
	assert.Equal(t, testInfoClusterName, info.OwnerReferences[0].Name)
	assert.Equal(t, clusterInfoManagedByValue, info.Labels[clusterInfoManagedByLabel], "managed-by label")
	assert.Equal(t, testInfoClusterName, info.Labels[api.ClusterNameLabel], "cluster-name label")
}

func TestClusterInfoReconciler_MissingKubeconfigSecretRequeues(t *testing.T) {
	t.Parallel()

	rec := buildClusterInfoReconciler(t, testCluster())

	result, err := rec.Reconcile(context.Background(), testClusterInfoRequest())
	require.NoError(t, err, "a missing secret is a requeue, not an error")
	assert.Equal(t, RequeueAfter, result.RequeueAfter, "a provisioning cluster must requeue")

	// The ClusterInfo exists the moment the Cluster does — with empty facts.
	info := &kommodityv1alpha1.ClusterInfo{}
	fetchErr := rec.Get(context.Background(), client.ObjectKey{
		Namespace: testClusterInfoNamespace, Name: testInfoClusterName,
	}, info)
	require.NoError(t, fetchErr, "the ClusterInfo must exist with empty facts")

	assert.Empty(t, info.Status.APIServer, "apiServer empty while the secret is missing")
	assert.Empty(t, info.Status.CACertificate, "CA empty while the secret is missing")
	assert.Empty(t, info.Status.OIDCAudience, "audience empty while the secret is missing")
	assert.Empty(t, info.Status.KubernetesVersion, "version empty while the secret is missing")
	require.Len(t, info.Status.Conditions, 1, "exactly one condition")
	assert.Equal(t, metav1.ConditionFalse, info.Status.Conditions[0].Status, "facts not ready")
	assert.Equal(t, kubeconfigSecretMissingReason, info.Status.Conditions[0].Reason, "missing-secret reason")
	require.Len(t, info.OwnerReferences, 1, "the ownerReference is set from the start")
	assert.Equal(t, clusterInfoManagedByValue, info.Labels[clusterInfoManagedByLabel], "managed-by label")
}

func TestClusterInfoReconciler_PartialFactsFillIn(t *testing.T) {
	t.Parallel()

	// The Cluster exists with its machine config and control plane, but no
	// kubeconfig secret yet: the observable facts land immediately.
	rec := buildClusterInfoReconciler(t,
		testCluster(),
		machineConfigSecret(),
		controlPlane(),
	)

	result, err := rec.Reconcile(context.Background(), testClusterInfoRequest())
	require.NoError(t, err, "a missing kubeconfig secret is a requeue, not an error")
	assert.Equal(t, RequeueAfter, result.RequeueAfter, "requeue until the kubeconfig exists")

	info := &kommodityv1alpha1.ClusterInfo{}
	fetchErr := rec.Get(context.Background(), client.ObjectKey{
		Namespace: testClusterInfoNamespace, Name: testInfoClusterName,
	}, info)
	require.NoError(t, fetchErr, "the ClusterInfo must exist with the partial facts")

	assert.Equal(t, testAudience, info.Status.OIDCAudience, "the audience is observable without the kubeconfig")
	assert.Equal(t, testK8sVer, info.Status.KubernetesVersion, "the version is observable without the kubeconfig")
	assert.Empty(t, info.Status.APIServer, "apiServer still empty")
	assert.Empty(t, info.Status.CACertificate, "CA still empty")
	require.Len(t, info.Status.Conditions, 1, "exactly one condition")
	assert.Equal(t, metav1.ConditionFalse, info.Status.Conditions[0].Status, "facts not ready yet")

	firstUID := info.UID
	firstResourceVersion := info.ResourceVersion

	// The kubeconfig secret arrives: the facts patch onto the same object.
	createErr := rec.Create(context.Background(), kubeconfigSecret(testKubeconfig(t)))
	require.NoError(t, createErr, "seeding the kubeconfig secret must succeed")

	_, err = rec.Reconcile(context.Background(), testClusterInfoRequest())
	require.NoError(t, err, "the follow-up reconcile must succeed")

	patched := &kommodityv1alpha1.ClusterInfo{}
	fetchErr = rec.Get(context.Background(), client.ObjectKey{
		Namespace: testClusterInfoNamespace, Name: testInfoClusterName,
	}, patched)
	require.NoError(t, fetchErr, "the ClusterInfo must still exist")

	assert.Equal(t, firstUID, patched.UID, "the facts patch in place, no recreate")
	assert.NotEqual(t, firstResourceVersion, patched.ResourceVersion, "the object advanced")

	assert.Equal(t, testAPIServer, patched.Status.APIServer, "apiServer patched in")
	assert.Equal(t, testCAPem, patched.Status.CACertificate, "CA patched in")
	assert.Equal(t, testAudience, patched.Status.OIDCAudience, "audience preserved")
	assert.Equal(t, testK8sVer, patched.Status.KubernetesVersion, "version preserved")
	require.Len(t, patched.Status.Conditions, 1, "exactly one condition")
	assert.Equal(t, metav1.ConditionTrue, patched.Status.Conditions[0].Status, "facts ready after the patch")
	assert.Equal(t, factsReadyReason, patched.Status.Conditions[0].Reason, "ready reason after the patch")
}

func TestClusterInfoReconciler_NeverCarriesCredentials(t *testing.T) {
	t.Parallel()

	kubeconfig := testKubeconfig(t)

	rec := buildClusterInfoReconciler(t,
		testCluster(),
		kubeconfigSecret(kubeconfig),
		machineConfigSecret(),
		controlPlane(),
	)

	_, err := rec.Reconcile(context.Background(), testClusterInfoRequest())
	require.NoError(t, err, "reconcile must succeed")

	info := &kommodityv1alpha1.ClusterInfo{}
	fetchErr := rec.Get(context.Background(), client.ObjectKey{
		Namespace: testClusterInfoNamespace, Name: testInfoClusterName,
	}, info)
	require.NoError(t, fetchErr, "the ClusterInfo must exist")

	// The credential material exists in the kubeconfig (guard against the
	// fixture itself being vacuous) — clientcmd.Write base64-encodes it.
	assert.Contains(t, string(kubeconfig), base64.StdEncoding.EncodeToString([]byte(testClientCertData)),
		"the fixture kubeconfig must actually carry the client cert")

	// The ClusterInfo — spec or status — must never carry it.
	assert.NotContains(t, info.Status.CACertificate, testClientCertData,
		"the CA field must not carry client certificate material")
	assert.NotContains(t, info.Status.CACertificate, testClientKeyData,
		"the CA field must not carry client key material")
	assert.NotContains(t, info.Status.APIServer, testTokenData,
		"the apiServer field must not carry the token")
	assert.Empty(t, info.Spec, "the spec must stay empty")
}

func TestClusterInfoReconciler_SecretRotationUpdatesFacts(t *testing.T) {
	t.Parallel()

	rec := buildClusterInfoReconciler(t,
		testCluster(),
		kubeconfigSecret(testKubeconfig(t)),
		machineConfigSecret(),
		controlPlane(),
	)

	key := client.ObjectKey{
		Namespace: testClusterInfoNamespace, Name: testInfoClusterName,
	}

	_, err := rec.Reconcile(context.Background(), testClusterInfoRequest())
	require.NoError(t, err, "first reconcile must succeed")

	// Rotate the kubeconfig to a new server URL and no CA.
	rotated := func(t *testing.T) []byte {
		t.Helper()

		cfg := clientcmdapi.NewConfig()
		cfg.CurrentContext = testContextName
		cfg.Clusters[testContextName] = &clientcmdapi.Cluster{
			Server: "https://192.0.2.11:6443",
		}
		cfg.Contexts[testContextName] = &clientcmdapi.Context{Cluster: testContextName}
		cfg.AuthInfos[testContextName] = &clientcmdapi.AuthInfo{}

		data, writeErr := clientcmd.Write(*cfg)
		require.NoError(t, writeErr, "failed to write rotated kubeconfig")

		return data
	}(t)

	updateErr := rec.Update(context.Background(), kubeconfigSecret(rotated))
	require.NoError(t, updateErr, "rotating the kubeconfig secret must succeed")

	_, err = rec.Reconcile(context.Background(), testClusterInfoRequest())
	require.NoError(t, err, "second reconcile must succeed")

	info := &kommodityv1alpha1.ClusterInfo{}
	fetchErr := rec.Get(context.Background(), key, info)
	require.NoError(t, fetchErr, "the ClusterInfo must still exist")

	assert.Equal(t, "https://192.0.2.11:6443", info.Status.APIServer,
		"a rotated kubeconfig must update the facts in place")
	assert.Empty(t, info.Status.CACertificate,
		"an absent CA stays empty after rotation, never a placeholder")
}
