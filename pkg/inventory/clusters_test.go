package inventory //nolint:testpackage // exercises unexported facts extraction and response assembly

import (
	"encoding/base64"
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
	testClusterName   = "dev-par01"
	testAPIServer     = "https://192.0.2.10:6443"
	testCACertificate = "-----BEGIN CERTIFICATE-----\nMIIBczCCAVmgAwIBAgIB\n-----END CERTIFICATE-----\n"
	testOIDCAudience  = "00000000-1111-2222-3333-444444444444"
	testK8sVersion      = "v1.36.6"
	secondClusterName = "stg-par01"
)

// testKubeconfig renders a kubeconfig with an admin credential; the credential
// must never leak into the inventory response.
func testKubeconfig(withCA bool) []byte {
	clusterCA := "    insecure-skip-tls-verify: true"
	if withCA {
		clusterCA = "    certificate-authority-data: " +
			base64.StdEncoding.EncodeToString([]byte(testCACertificate))
	}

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
`, testClusterName, testAPIServer, clusterCA, testClusterName,
		base64.StdEncoding.EncodeToString([]byte("admin-cert")),
		base64.StdEncoding.EncodeToString([]byte("admin-key-not-a-secret-we-return"))))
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

func kubeconfigSecret(kubeconfig []byte) *corev1.Secret {
	return &corev1.Secret{
		Name:      testClusterName + kubeconfigSecretSuffix,
		Namespace: config.KommodityNamespace,
		Data: map[string][]byte{
			secretValueKey: kubeconfig,
		},
	}
}

func machineConfigSecret(machineConfig []byte) *corev1.Secret {
	return &corev1.Secret{
		Name:      testClusterName + controlPlaneBootstrapInfix + "abc" + bootstrapDataSuffix,
		Namespace: api.DefaultNamespace,
		Labels: map[string]string{
			api.ClusterNameLabel: testClusterName,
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
				api.ClusterNameLabel: testClusterName,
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

func TestGetKubeconfigFacts(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(testKubeconfig(true)),
	)

	apiServer, caCertificate, err := getKubeconfigFacts(t.Context(), testClusterName, kubeClient)
	require.NoError(t, err)

	assert.Equal(t, testAPIServer, apiServer)
	assert.Equal(t, testCACertificate, caCertificate)
}

func TestGetKubeconfigFactsNoCA(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(testKubeconfig(false)),
	)

	apiServer, caCertificate, err := getKubeconfigFacts(t.Context(), testClusterName, kubeClient)
	require.NoError(t, err)

	assert.Equal(t, testAPIServer, apiServer)
	assert.Empty(t, caCertificate)
}

func TestGetKubeconfigFactsMissingSecret(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset()

	_, _, err := getKubeconfigFacts(t.Context(), testClusterName, kubeClient)
	require.Error(t, err)

	assert.ErrorContains(t, err, "failed to get kubeconfig secret")
}

func TestGetKubeconfigFactsEmptySecret(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(nil),
	)

	_, _, err := getKubeconfigFacts(t.Context(), testClusterName, kubeClient)
	require.ErrorIs(t, err, ErrKubeConfigSecretIsEmpty)
}

func TestGetKubeconfigFactsUnparsable(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret([]byte("this is not yaml: [")),
	)

	_, _, err := getKubeconfigFacts(t.Context(), testClusterName, kubeClient)
	require.Error(t, err)
}

func TestGetOIDCAudience(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset(
		machineConfigSecret(testMachineConfig(testOIDCAudience)),
	)

	audience, err := getOIDCAudience(t.Context(), testClusterName, kubeClient)
	require.NoError(t, err)

	assert.Equal(t, testOIDCAudience, audience)
}

func TestGetOIDCAudienceWithoutOIDCConfig(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset(
		machineConfigSecret(testMachineConfig("")),
	)

	audience, err := getOIDCAudience(t.Context(), testClusterName, kubeClient)
	require.NoError(t, err)

	assert.Empty(t, audience)
}

func TestGetOIDCAudienceNoMachineConfig(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset()

	_, err := getOIDCAudience(t.Context(), testClusterName, kubeClient)
	require.ErrorIs(t, err, ErrNoMachineConfigSecret)
}

func TestBuildClusterInventory(t *testing.T) {
	t.Parallel()

	ctrlClient := newFakeCtrlClient(t,
		[]string{testClusterName, secondClusterName},
		map[string]string{testClusterName: testK8sVersion},
	)

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(testKubeconfig(true)),
		machineConfigSecret(testMachineConfig(testOIDCAudience)),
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

	// stg-par01 has no kubeconfig secret and no machine config: it is still
	// listed, with empty facts — the endpoint is total.
	assert.Equal(t, ClusterInventoryItem{
		Name:              secondClusterName,
		KubernetesVersion: api.UnknownVersion,
	}, response.Clusters[1])
}

func TestBuildClusterInventoryNeverReturnsCredentials(t *testing.T) {
	t.Parallel()

	ctrlClient := newFakeCtrlClient(t, []string{testClusterName}, nil)

	kubeClient := k8sfake.NewSimpleClientset(
		kubeconfigSecret(testKubeconfig(true)),
		machineConfigSecret(testMachineConfig(testOIDCAudience)),
	)

	response, err := buildClusterInventory(t.Context(), ctrlClient, kubeClient)
	require.NoError(t, err)
	require.Len(t, response.Clusters, 1)

	item := response.Clusters[0]

	// The kubeconfig in the secret carries admin credentials; only the
	// endpoint and CA may appear in the inventory response.
	assert.Equal(t, testAPIServer, item.APIServer)
	assert.Equal(t, testCACertificate, item.CACertificate)
	assert.NotContains(t, item.APIServer, "admin-key")
	assert.NotContains(t, item.CACertificate, "admin-key")
}

func TestBuildClusterInventorySortedByName(t *testing.T) {
	t.Parallel()

	ctrlClient := newFakeCtrlClient(t, []string{"zeta", "alpha"}, nil)
	kubeClient := k8sfake.NewSimpleClientset()

	response, err := buildClusterInventory(t.Context(), ctrlClient, kubeClient)
	require.NoError(t, err)
	require.Len(t, response.Clusters, 2)

	assert.Equal(t, "alpha", response.Clusters[0].Name)
	assert.Equal(t, "zeta", response.Clusters[1].Name)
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
