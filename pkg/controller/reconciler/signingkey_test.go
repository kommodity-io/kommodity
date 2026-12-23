//nolint:testpackage // white-box tests exercise the unexported rotation helpers
package reconciler

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testOldToken         = "token-signed-with-the-replaced-key"
	testUserNS           = "team-a"
	testRotatedClusterNS = "kube-system"
	testRotatedCluster   = "workload"
	testOwnerKind        = "ConfigMap"
	testOwnerName        = "owner"
	testCustomLabel      = "example.com/team"
	testCustomAnnot      = "example.com/note"
	testSAName           = "builder"
	testOpaqueSecret     = "unrelated"
)

func newTokenSecret(namespace string, name string, labels map[string]string) *corev1.Secret {
	return &corev1.Secret{
		Name:      name,
		Namespace: namespace,
		Labels:    labels,
		Annotations: map[string]string{
			serviceAccountNameAnnotation: testSAName,
			serviceAccountUIDAnnotation:  "sa-uid",
			testCustomAnnot:              "keep",
		},
		OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "v1", Kind: testOwnerKind, Name: testOwnerName, UID: "owner-uid"},
		},
		Type: corev1.SecretTypeServiceAccountToken,
		Data: map[string][]byte{corev1.ServiceAccountTokenKey: []byte(testOldToken)},
	}
}

// TestSigningKeyReconcilerRotatesAllTokenSecrets asserts that regenerating the signing key rotates
// service account token secrets in every namespace, including ones that don't belong to a workload
// cluster, and that the replacements keep their metadata.
func TestSigningKeyReconcilerRotatesAllTokenSecrets(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))

	clusterToken := newTokenSecret(testRotatedClusterNS, testRotatedCluster+"-token",
		map[string]string{clusterNameLabel: testRotatedCluster})
	userToken := newTokenSecret(testUserNS, testSAName+"-token",
		map[string]string{testCustomLabel: "keep"})
	unrelated := &corev1.Secret{
		Name:      testOpaqueSecret,
		Namespace: testUserNS,
		Type:      corev1.SecretTypeOpaque,
		Data:      map[string][]byte{corev1.ServiceAccountTokenKey: []byte(testOldToken)},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(clusterToken, userToken, unrelated).Build()

	keyRequests := 0
	signingKeyReconciler := &SigningKeyReconciler{
		Client: fakeClient,
		GetOrCreateSigningKey: func(_ context.Context, _ corev1client.CoreV1Interface) (any, error) {
			keyRequests++

			return struct{}{}, nil
		},
	}

	_, err := signingKeyReconciler.Reconcile(context.Background(), ctrl.Request{})
	require.NoError(t, err)
	assert.Equal(t, 1, keyRequests)

	for _, original := range []*corev1.Secret{clusterToken, userToken} {
		rotated := &corev1.Secret{}
		require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(original), rotated))

		assert.Empty(t, rotated.Data[corev1.ServiceAccountTokenKey], "%s must be rotated", original.Name)
		assert.Equal(t, corev1.SecretTypeServiceAccountToken, rotated.Type)
		assert.Equal(t, original.Labels, rotated.Labels)
		assert.Equal(t, testSAName, rotated.Annotations[serviceAccountNameAnnotation])
		assert.Equal(t, "keep", rotated.Annotations[testCustomAnnot])
		assert.NotContains(t, rotated.Annotations, serviceAccountUIDAnnotation)
		assert.Equal(t, original.OwnerReferences, rotated.OwnerReferences)
	}

	untouched := &corev1.Secret{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(unrelated), untouched))
	assert.Equal(t, testOldToken, string(untouched.Data[corev1.ServiceAccountTokenKey]))
}
