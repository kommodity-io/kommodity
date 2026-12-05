package integration_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	isolationNamespace  = "namespace-isolation"
	isolatedObjectName  = "isolated"
	isolationNamespaceA = "default"
	isolationDataKey    = "namespace"
)

// TestNamespacedObjectsAreIsolated checks that same-named namespaced objects
// in different namespaces are independent. pkg/storage used to key them
// without their namespace, so creating the second one failed with
// AlreadyExists and reading it returned the first namespace's object.
func TestNamespacedObjectsAreIsolated(t *testing.T) {
	t.Parallel()

	client, err := kubernetes.NewForConfig(env.KommodityCfg)
	require.NoError(t, err)

	ctx := context.Background()

	_, err = client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{Name: isolationNamespace}, metav1.CreateOptions{})
	require.NoError(t, err)

	namespaces := []string{isolationNamespaceA, isolationNamespace}

	for _, namespace := range namespaces {
		_, err = client.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
			Name: isolatedObjectName,
			Data: map[string]string{isolationDataKey: namespace},
		}, metav1.CreateOptions{})
		require.NoError(t, err, "creating ConfigMap in %s", namespace)

		_, err = client.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
			Name: isolatedObjectName,
			Data: map[string][]byte{isolationDataKey: []byte(namespace)},
		}, metav1.CreateOptions{})
		require.NoError(t, err, "creating Secret in %s", namespace)
	}

	for _, namespace := range namespaces {
		configMap, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, isolatedObjectName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, namespace, configMap.Namespace)
		assert.Equal(t, namespace, configMap.Data[isolationDataKey])

		secret, err := client.CoreV1().Secrets(namespace).Get(ctx, isolatedObjectName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, namespace, secret.Namespace)
		assert.Equal(t, []byte(namespace), secret.Data[isolationDataKey])
	}

	configMaps, err := client.CoreV1().ConfigMaps(isolationNamespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, configMaps.Items, 1, "a namespaced list must only return that namespace's objects")
	assert.Equal(t, isolationNamespace, configMaps.Items[0].Namespace)

	err = client.CoreV1().ConfigMaps(isolationNamespace).Delete(ctx, isolatedObjectName, metav1.DeleteOptions{})
	require.NoError(t, err)

	_, err = client.CoreV1().ConfigMaps(isolationNamespace).Get(ctx, isolatedObjectName, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected NotFound after delete, got: %v", err)

	_, err = client.CoreV1().ConfigMaps(isolationNamespaceA).Get(ctx, isolatedObjectName, metav1.GetOptions{})
	require.NoError(t, err, "deleting one namespace's object must not affect the other's")
}
