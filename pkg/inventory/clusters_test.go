package inventory //nolint:testpackage // exercises unexported facts extraction and response assembly

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/ui/api"
	taloscontrolplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testClusterName   = "cluster-4f8b2c"
	secondClusterName = "cluster-9d1e77"
	testAPIServer     = "https://192.0.2.10:6443"
	testCACertificate = "-----BEGIN CERTIFICATE-----\nMIIBczCCAVmgAwIBAgIB\n-----END CERTIFICATE-----\n"
	testOIDCAudience  = "00000000-1111-2222-3333-444444444444"
	testK8sVersion    = "v1.36.6"
	testClientCertB64 = "YWRtaW4tY2VydA=="
	// testClientKey is the credential material that must never appear in the
	// inventory response, raw or base64-encoded.
	testClientKey = "admin-key-not-a-secret-we-return"
)

// testKubeconfig renders a kubeconfig with an admin credential; the credential
// must never leak into the inventory response.
func testKubeconfig(withCA bool) []byte {
	clusterCA := "    insecure-skip-tls-verify: true"
	if withCA {
		clusterCA = "    certificate-authority-data: " +
			base64.StdEncoding.EncodeToString([]byte(testCACertificate))
	}

	clientKeyB64 := base64.StdEncoding.EncodeToString([]byte(testClientKey))

	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %s
  cluster:
    server: %s
%s
contexts:
- name: default
  context:
    cluster: %s
    user: admin
current-context: default
users:
- name: admin
  user:
    client-certificate-data: %s
    client-key-data: %s
`, testClusterName, testAPIServer, clusterCA, testClusterName, testClientCertB64, clientKeyB64))
}

// testMachineConfig renders a Talos machine config with optional OIDC apiserver extraArgs.
func testMachineConfig(oidcClientID string) []byte {
	extraArgs := "      {}"
	if oidcClientID != "" {
		extraArgs = "      oidc-issuer-url: https://issuer.example\n      oidc-client-id: " + oidcClientID
	}

	return []byte(fmt.Sprintf(`version: v1alpha1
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
%s
`, extraArgs))
}

func kubeconfigSecret(clusterName string, kubeconfig []byte) *corev1.Secret {
	return &corev1.Secret{
		Name:      clusterName + kubeconfigSecretSuffix,
		Namespace: config.KommodityNamespace,
		Data: map[string][]byte{
			secretValueKey: kubeconfig,
		},
	}
}

func machineConfigSecret(clusterName string, machineConfig []byte) *corev1.Secret {
	return &corev1.Secret{
		Name:      clusterName + "-controlplane-abc-bootstrap-data",
		Namespace: api.DefaultNamespace,
		Labels: map[string]string{
			api.ClusterNameLabel: clusterName,
		},
		Data: map[string][]byte{
			secretValueKey: machineConfig,
		},
	}
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()

	err := clusterv1.AddToScheme(scheme)
	require.NoError(t, err)

	err = taloscontrolplanev1.AddToScheme(scheme)
	require.NoError(t, err)

	return scheme
}

func newFakeCtrlClient(
	t *testing.T,
	clusters []string,
	controlPlanes map[string]string,
) ctrlclient.Client {
	t.Helper()

	objects := make([]ctrlclient.Object, 0, len(clusters)+len(controlPlanes))

	for _, name := range clusters {
		objects = append(objects, &clusterv1.Cluster{
			Name:      name,
			Namespace: api.DefaultNamespace,
		})
	}

	for clusterName, version := range controlPlanes {
		objects = append(objects, &taloscontrolplanev1.TalosControlPlane{
			Name:      clusterName + "-cp",
			Namespace: api.DefaultNamespace,
			Labels: map[string]string{
				api.ClusterNameLabel: clusterName,
			},
			Spec: taloscontrolplanev1.TalosControlPlaneSpec{
				Version: version,
			},
		})
	}

	return ctrlfake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(objects...).
		Build()
}

func TestParseKubeconfigFacts(t *testing.T) {
	t.Parallel()

	facts, err := parseKubeconfigFacts(testKubeconfig(true))
	require.NoError(t, err)

	assert.Equal(t, testAPIServer, facts.apiServer)
	assert.Equal(t, testCACertificate, facts.caCertificate)
}

func TestParseKubeconfigFactsNoCA(t *testing.T) {
	t.Parallel()

	facts, err := parseKubeconfigFacts(testKubeconfig(false))
	require.NoError(t, err)

	assert.Equal(t, testAPIServer, facts.apiServer)
	assert.Empty(t, facts.caCertificate)
}

func TestParseKubeconfigFactsEmpty(t *testing.T) {
	t.Parallel()

	_, err := parseKubeconfigFacts(nil)
	require.ErrorIs(t, err, api.ErrKubeConfigSecretIsEmpty)
}

func TestParseKubeconfigFactsUnparsable(t *testing.T) {
	t.Parallel()

	_, err := parseKubeconfigFacts([]byte("this is not yaml: ["))
	require.Error(t, err)
}

func TestFetchKubeconfigFacts(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(testClusterName, testKubeconfig(true)),
		kubeconfigSecret(secondClusterName, testKubeconfig(false)),
		// Not a kubeconfig secret: ignored.
		kubeconfigSecret("other", nil),
		kubeconfigSecret("broken", []byte("not yaml")),
	)

	facts, err := fetchKubeconfigFacts(t.Context(), kubeClient)
	require.NoError(t, err)
	require.Len(t, facts, 2)

	assert.Equal(t, kubeconfigFacts{
		apiServer:     testAPIServer,
		caCertificate: testCACertificate,
	}, facts[testClusterName])

	assert.Equal(t, kubeconfigFacts{apiServer: testAPIServer}, facts[secondClusterName])
}

func TestFetchOIDCAudiences(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset(
		machineConfigSecret(testClusterName, testMachineConfig(testOIDCAudience)),
		machineConfigSecret(secondClusterName, testMachineConfig("")),
	)

	audiences, err := fetchOIDCAudiences(t.Context(), kubeClient)
	require.NoError(t, err)
	require.Len(t, audiences, 2)

	assert.Equal(t, testOIDCAudience, audiences[testClusterName])
	assert.Empty(t, audiences[secondClusterName])
}

func TestOIDCAudienceFromMachineConfigUnparsable(t *testing.T) {
	t.Parallel()

	_, err := oidcAudienceFromMachineConfig([]byte("this is not yaml: ["))
	require.Error(t, err)
}

func TestBuildClusterInventory(t *testing.T) {
	t.Parallel()

	ctrlClient := newFakeCtrlClient(t,
		[]string{testClusterName, secondClusterName},
		map[string]string{testClusterName: testK8sVersion},
	)

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(testClusterName, testKubeconfig(true)),
		machineConfigSecret(testClusterName, testMachineConfig(testOIDCAudience)),
	)

	response, err := buildClusterInventory(t.Context(), ctrlClient, kubeClient)
	require.NoError(t, err)
	require.Len(t, response.Clusters, 2)

	assert.Equal(t, ClusterInventoryItem{
		Name:              testClusterName,
		APIServer:         testAPIServer,
		CACertificate:     testCACertificate,
		OIDCAudience:      testOIDCAudience,
		KubernetesVersion: testK8sVersion,
	}, response.Clusters[0])

	// The second cluster has no kubeconfig secret and no machine config: it is still
	// listed, with empty facts — the endpoint is total.
	assert.Equal(t, ClusterInventoryItem{
		Name: secondClusterName,
	}, response.Clusters[1])
}

// TestBuildClusterInventoryNeverReturnsCredentials is the endpoint's
// security premise: the admin credentials in the kubeconfig secrets must
// never appear in the serialized response.
func TestBuildClusterInventoryNeverReturnsCredentials(t *testing.T) {
	t.Parallel()

	ctrlClient := newFakeCtrlClient(t, []string{testClusterName}, nil)

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(testClusterName, testKubeconfig(true)),
		machineConfigSecret(testClusterName, testMachineConfig(testOIDCAudience)),
	)

	response, err := buildClusterInventory(t.Context(), ctrlClient, kubeClient)
	require.NoError(t, err)
	require.Len(t, response.Clusters, 1)

	body, err := json.Marshal(response)
	require.NoError(t, err)

	serialized := string(body)

	clientKeyB64 := base64.StdEncoding.EncodeToString([]byte(testClientKey))

	assert.NotContains(t, serialized, testClientKey)
	assert.NotContains(t, serialized, clientKeyB64)
	assert.NotContains(t, serialized, testClientCertB64)
}

func TestBuildClusterInventorySortedByName(t *testing.T) {
	t.Parallel()

	ctrlClient := newFakeCtrlClient(t, []string{"cluster-9f2e01", "cluster-0a1b77"}, nil)
	kubeClient := k8sfake.NewSimpleClientset()

	response, err := buildClusterInventory(t.Context(), ctrlClient, kubeClient)
	require.NoError(t, err)
	require.Len(t, response.Clusters, 2)

	assert.Equal(t, "cluster-0a1b77", response.Clusters[0].Name)
	assert.Equal(t, "cluster-9f2e01", response.Clusters[1].Name)
}

func TestBuildClusterInventoryListError(t *testing.T) {
	t.Parallel()

	// A client with an empty scheme cannot list CAPI clusters, which makes
	// the cluster listing fail.
	ctrlClient := ctrlfake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	kubeClient := k8sfake.NewSimpleClientset()

	response, err := buildClusterInventory(t.Context(), ctrlClient, kubeClient)
	require.Error(t, err)
	require.Nil(t, response)
}
