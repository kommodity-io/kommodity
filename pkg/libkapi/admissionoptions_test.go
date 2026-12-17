package libkapi_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"

	"github.com/kommodity-io/kommodity/pkg/libkapi"
)

const lifecycleMissingNamespace = "lifecycle-missing-namespace"

// TestServerWithoutNamespaceLifecycleAllowsMissingNamespaces pins the
// default: without WithAdmissionPlugins(AdmissionPluginNamespaceLifecycle),
// writes into a namespace that doesn't exist succeed, as they always have.
func TestServerWithoutNamespaceLifecycleAllowsMissingNamespaces(t *testing.T) {
	t.Parallel()

	kubeClient := newKubeClient(t, startTestServer(t, "lifecycle-off.db"))

	_, err := kubeClient.CoreV1().ConfigMaps(lifecycleMissingNamespace).Create(context.Background(),
		newLifecycleConfigMap(), metav1.CreateOptions{})
	require.NoError(t, err)
}

func TestServerWithNamespaceLifecycle(t *testing.T) {
	t.Parallel()

	kubeClient := newKubeClient(t, startTestServer(t, "lifecycle-on.db",
		libkapi.WithAdmissionPlugins(libkapi.AdmissionPluginNamespaceLifecycle)))

	ctx := context.Background()

	_, err := kubeClient.CoreV1().ConfigMaps(lifecycleMissingNamespace).Create(ctx,
		newLifecycleConfigMap(), metav1.CreateOptions{})
	require.Error(t, err)
	assert.True(t, apierrors.IsNotFound(err), "expected NotFound for a missing namespace, got: %v", err)

	err = kubeClient.CoreV1().Namespaces().Delete(ctx, metav1.NamespaceDefault, metav1.DeleteOptions{})
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err), "expected the default namespace to be undeletable, got: %v", err)

	_, err = kubeClient.CoreV1().ConfigMaps(metav1.NamespaceDefault).Create(ctx,
		newLifecycleConfigMap(), metav1.CreateOptions{})
	require.NoError(t, err, "writes into an existing namespace must still succeed")
}

func TestWithAdmissionPluginsRejectsUnsupportedPlugins(t *testing.T) {
	t.Parallel()

	_, err := libkapi.New(context.Background(),
		libkapi.WithAdmissionPlugins(libkapi.AdmissionPluginNamespaceLifecycle, "ValidatingAdmissionPolicy"))
	require.ErrorIs(t, err, libkapi.ErrUnsupportedAdmissionPlugin)
}

func newKubeClient(t *testing.T, restConfig *restclient.Config) kubernetes.Interface {
	t.Helper()

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)

	return kubeClient
}

func newLifecycleConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{GenerateName: "lifecycle-"}
}
