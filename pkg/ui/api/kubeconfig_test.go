package api_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/ui/api"
)

const (
	// kubeconfigTestCluster is the cluster whose kubeconfig secret is read.
	kubeconfigTestCluster = "test-cluster"
	// kubeconfigTestData is the kubeconfig payload stored in the secret.
	kubeconfigTestData = "apiVersion: v1\nkind: Config\n"
)

// kubeconfigTestSecret returns the cluster's kubeconfig secret as CAPI
// creates it: named "<cluster>-kubeconfig" in the cluster's namespace.
func kubeconfigTestSecret() *corev1.Secret {
	return &corev1.Secret{
		Name:      kubeconfigTestCluster + "-kubeconfig",
		Namespace: api.DefaultNamespace,
		Data:      map[string][]byte{"value": []byte(kubeconfigTestData)},
	}
}

// TestGetKubeConfigReadsClusterNamespaceSecret verifies GetKubeConfig reads
// the kubeconfig secret from the cluster's namespace, not Kommodity's own:
// the storage layer keys secrets by namespace, so a kommodity-system
// lookup returns NotFound even though the secret exists.
func TestGetKubeConfigReadsClusterNamespaceSecret(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	kubeClient := fake.NewSimpleClientset(kubeconfigTestSecret())

	kubeConfigBytes, err := api.GetKubeConfig(ctx, kubeconfigTestCluster, kubeClient)
	require.NoError(t, err)
	assert.Equal(t, kubeconfigTestData, string(kubeConfigBytes))

	// The secret must not resolve from Kommodity's own namespace.
	_, err = kubeClient.CoreV1().Secrets(config.KommodityNamespace).Get(
		ctx, kubeconfigTestCluster+"-kubeconfig", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "secret must not be read from the Kommodity namespace")
}

// TestGetKubeConfigMissingSecretReturnsError verifies the missing-secret
// error names the secret so the failing lookup is identifiable in logs.
func TestGetKubeConfigMissingSecretReturnsError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	kubeClient := fake.NewSimpleClientset()

	_, err := api.GetKubeConfig(ctx, kubeconfigTestCluster, kubeClient)
	require.Error(t, err)
	assert.Contains(t, err.Error(), kubeconfigTestCluster+"-kubeconfig")
}
