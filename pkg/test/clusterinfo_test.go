package integration_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	clusterInfoGroup               = "k8s.kommodity.io"
	clusterInfoVersion             = "v1alpha1"
	clusterInfoResource            = "clusterinfos"
	testInfoIntegrationName        = "clusterinfo-integration"
	testInfoIntegrationHost        = "https://192.0.2.10:6443"
	testInfoIntegrationCA          = "-----BEGIN CERTIFICATE-----\nintegration-test-ca\n-----END CERTIFICATE-----"
	clusterInfoIntegrationTimeout  = 2 * time.Minute
)

func clusterInfoGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: clusterInfoGroup, Version: clusterInfoVersion, Resource: clusterInfoResource}
}

func capiClusterGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta1", Resource: "clusters"}
}

// TestClusterInfoDiscovery asserts the ClusterInfo CRD is served.
func TestClusterInfoDiscovery(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	groups, err := client.Discovery().ServerGroups()
	require.NoError(t, err)

	for _, group := range groups.Groups {
		if group.Name != clusterInfoGroup {
			continue
		}

		assert.Len(t, group.Versions, 1, "one served version")
		assert.Equal(t, clusterInfoVersion, group.Versions[0].Version)

		return
	}

	t.Fatalf("api group %s is not served", clusterInfoGroup)
}

// TestClusterInfoReaderRoleApplied asserts the reader ClusterRole lands
// with the CRD; the binding needs KOMMODITY_CLUSTER_INFO_READERS configured.
func TestClusterInfoReaderRoleApplied(t *testing.T) {
	t.Parallel()

	dyn, err := dynamic.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	role, err := dyn.Resource(schema.GroupVersionResource{
		Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles",
	}).Get(context.Background(), "kommodity:clusterinfos-reader", metav1.GetOptions{})
	require.NoError(t, err, "the reader ClusterRole must apply with the CRD")

	rules, _, ruleErr := unstructured.NestedSlice(role.Object, "rules")
	require.NoError(t, ruleErr)
	require.Len(t, rules, 1, "one rule")

	first, ok := rules[0].(map[string]any)
	require.True(t, ok, "a rule is a map")
	assert.Equal(t, []any{"get", "list", "watch"}, first["verbs"], "read-only verbs only")
}

// TestClusterInfoLifecycle mirrors a Cluster into a ClusterInfo and garbage
// collects it with the Cluster.
func TestClusterInfoLifecycle(t *testing.T) {
	t.Parallel()

	dyn, err := dynamic.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	createBareCluster(t, dyn)
	t.Cleanup(func() {
		deleteBareCluster(t, dyn)
	})

	upsertKubeconfigSecret(t)

	err = helpers.WaitForK8sResourceCreation(env.KommodityCfg, byotNamespace,
		testInfoIntegrationName, clusterInfoGroup, clusterInfoVersion, clusterInfoResource,
		"status.apiServer", testInfoIntegrationHost, clusterInfoIntegrationTimeout, 1)
	require.NoError(t, err)

	info, err := dyn.Resource(clusterInfoGVR()).Namespace(byotNamespace).
		Get(context.Background(), testInfoIntegrationName, metav1.GetOptions{})
	require.NoError(t, err)
	assertMirrorFacts(t, info)

	// Deleting the Cluster garbage-collects the ClusterInfo.
	err = dyn.Resource(capiClusterGVR()).Namespace(byotNamespace).
		Delete(context.Background(), testInfoIntegrationName, metav1.DeleteOptions{})
	require.NoError(t, err)

	err = helpers.WaitForK8sResourceDeletion(env.KommodityCfg, byotNamespace,
		testInfoIntegrationName, clusterInfoGroup, clusterInfoVersion, clusterInfoResource,
		"", "", clusterInfoIntegrationTimeout)
	require.NoError(t, err)
}

func createBareCluster(t *testing.T, dyn dynamic.Interface) {
	t.Helper()

	bareCluster := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta1",
		"kind":       "Cluster",
		"metadata": map[string]any{
			"name":      testInfoIntegrationName,
			"namespace": byotNamespace,
		},
		// CAPI 1.15 rejects a Cluster without any reference. The ByotCluster does not exist.
		"spec": map[string]any{
			"infrastructureRef": map[string]any{
				"apiVersion": "infrastructure.cluster.x-k8s.io/v1alpha1",
				"kind":       "ByotCluster",
				"name":       testInfoIntegrationName,
			},
		},
	}}

	_, err := dyn.Resource(capiClusterGVR()).Namespace(byotNamespace).
		Create(context.Background(), bareCluster, metav1.CreateOptions{})

	if apierrors.IsAlreadyExists(err) {
		// A previous run's teardown raced; reuse the cluster.
		return
	}

	require.NoError(t, err)
}

func deleteBareCluster(t *testing.T, dyn dynamic.Interface) {
	t.Helper()

	err := dyn.Resource(capiClusterGVR()).Namespace(byotNamespace).
		Delete(context.Background(), testInfoIntegrationName, metav1.DeleteOptions{})

	// The test body already deleted it for the GC proof.
	if !apierrors.IsNotFound(err) {
		require.NoError(t, err)
	}
}

func upsertKubeconfigSecret(t *testing.T) {
	t.Helper()

	kubeClient, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	kubeconfigBytes := seedKubeconfig(t)

	secret := &corev1.Secret{
		ObjectMeta: seedKubeconfigSecretMeta(),
		Data:       map[string][]byte{"value": kubeconfigBytes},
	}

	_, err = kubeClient.CoreV1().Secrets(byotNamespace).
		Create(context.Background(), secret, metav1.CreateOptions{})

	if !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)

		return
	}

	_, err = kubeClient.CoreV1().Secrets(byotNamespace).
		Update(context.Background(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func seedKubeconfigSecretMeta() metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:      testInfoIntegrationName + "-kubeconfig",
		Namespace: byotNamespace,
	}
}

func seedKubeconfig(t *testing.T) []byte {
	t.Helper()

	cfg := clientcmdapi.NewConfig()
	cfg.CurrentContext = "admin"
	cfg.Clusters["admin"] = &clientcmdapi.Cluster{
		Server:                   testInfoIntegrationHost,
		CertificateAuthorityData: []byte(testInfoIntegrationCA),
	}
	cfg.Contexts["admin"] = &clientcmdapi.Context{Cluster: "admin"}
	cfg.AuthInfos["admin"] = &clientcmdapi.AuthInfo{
		Token: "integration-secret-token",
	}

	kubeconfigBytes, err := clientcmd.Write(*cfg)
	require.NoError(t, err)

	return kubeconfigBytes
}

func assertMirrorFacts(t *testing.T, info *unstructured.Unstructured) {
	t.Helper()

	caCertificate, _, err := unstructured.NestedString(info.Object, "status", "caCertificate")
	require.NoError(t, err)
	assert.Equal(t, testInfoIntegrationCA, caCertificate, "the CA PEM must be mirrored")

	infoJSON, marshalErr := json.Marshal(info.Object)
	require.NoError(t, marshalErr)

	// The kubeconfig's token must never reach the ClusterInfo.
	assert.NotContains(t, string(infoJSON), "integration-secret-token",
		"the kubeconfig token must never reach the ClusterInfo")
}
