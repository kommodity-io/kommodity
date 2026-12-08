package v1alpha1_test

import (
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
)

// knownClusterInfoList is a known-good list as the API server returns it.
const knownClusterInfoList = `{
	"apiVersion": "k8s.kommodity.io/v1alpha1",
	"kind": "ClusterInfoList",
	"items": [
		{
			"metadata": {"name": "prod", "namespace": "clusters"},
			"status": {
				"apiServer": "https://prod.example.com:6443",
				"caCertificate": "-----BEGIN CERTIFICATE-----",
				"oidcAudience": "https://sts.example.com/prod",
				"kubernetesVersion": "v1.32.6",
				"observedGeneration": 3,
				"conditions": [
					{
						"type": "Ready",
						"status": "True",
						"observedGeneration": 3,
						"lastTransitionTime": "2026-12-08T09:00:00Z",
						"reason": "Synced",
						"message": "mirror is up to date"
					}
				]
			}
		}
	]
}`

func decodeClusterInfoList(t *testing.T) *v1alpha1.ClusterInfoList {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme), "the group registers with a bare scheme")

	codecs := serializer.NewCodecFactory(scheme)

	obj, gvk, err := codecs.UniversalDeserializer().Decode([]byte(knownClusterInfoList), nil, nil)
	require.NoError(t, err, "a consumer typed-decodes a clusterinfos list")
	assert.Equal(t, v1alpha1.GroupVersion.WithKind("ClusterInfoList"), *gvk, "decoded as the served kind")

	list, ok := obj.(*v1alpha1.ClusterInfoList)
	require.True(t, ok, "decoded into the typed list")

	return list
}

func TestDecodeClusterInfoList(t *testing.T) {
	t.Parallel()

	list := decodeClusterInfoList(t)
	require.Len(t, list.Items, 1, "one item decodes")

	info := list.Items[0]
	assert.Equal(t, "prod", info.Name, "the item name decodes")
	assert.Equal(t, "clusters", info.Namespace, "the item namespace decodes")
}

func TestDecodeClusterInfoStatus(t *testing.T) {
	t.Parallel()

	list := decodeClusterInfoList(t)
	require.Len(t, list.Items, 1, "one item decodes")

	status := list.Items[0].Status
	assert.Equal(t, "https://prod.example.com:6443", status.APIServer, "apiServer decodes")
	assert.Equal(t, "-----BEGIN CERTIFICATE-----", status.CACertificate, "caCertificate decodes")
	assert.Equal(t, "https://sts.example.com/prod", status.OIDCAudience, "oidcAudience decodes")
	assert.Equal(t, "v1.32.6", status.KubernetesVersion, "kubernetesVersion decodes")
	assert.Equal(t, int64(3), status.ObservedGeneration, "observedGeneration decodes")

	require.Len(t, status.Conditions, 1, "one condition decodes")

	condition := status.Conditions[0]
	assert.Equal(t, "Ready", condition.Type, "the condition type decodes")
	assert.Equal(t, metav1.ConditionTrue, condition.Status, "the condition status decodes")
	assert.Equal(t, int64(3), condition.ObservedGeneration, "the condition generation decodes")
	assert.True(t, condition.LastTransitionTime.Time.
		Equal(time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)), "the transition time decodes")
	assert.Equal(t, "Synced", condition.Reason, "the condition reason decodes")
	assert.Equal(t, "mirror is up to date", condition.Message, "the condition message decodes")
}
