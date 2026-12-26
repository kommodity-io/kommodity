package reconciler

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
)

func TestCoreEventRecorderForwardsReasonAndNote(t *testing.T) {
	t.Parallel()

	fake := record.NewFakeRecorder(1)

	coreEventRecorder{recorder: fake}.Eventf(
		&corev1.Secret{}, nil, corev1.EventTypeWarning, "EtcdUnhealthy", "Upgrade", "%d of %d members", 1, 3)

	assert.Equal(t, "Warning EtcdUnhealthy 1 of 3 members", <-fake.Events)
}
