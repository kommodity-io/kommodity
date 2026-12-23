package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
)

// Cluster API lists these kinds in pages, which a cache refuses. A Machine with a Node then never goes away.
func TestClusterCacheDoesNotCacheKindsThatAreListedInPages(t *testing.T) {
	t.Parallel()

	uncached := clusterCacheClientOptions().Cache.DisableFor

	assert.Contains(t, uncached, &corev1.Pod{})
	assert.Contains(t, uncached, &corev1.PersistentVolume{})
	assert.Contains(t, uncached, &storagev1.VolumeAttachment{})
	assert.Contains(t, uncached, &corev1.Secret{})
	assert.Contains(t, uncached, &appsv1.Deployment{})
}
