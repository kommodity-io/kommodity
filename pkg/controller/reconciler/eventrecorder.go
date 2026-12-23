package reconciler

import (
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/tools/record"
)

// coreEventRecorder writes core/v1 events for a controller that expects the events.k8s.io API.
// Kommodity does not serve that API, so such events would be rejected and lost.
type coreEventRecorder struct {
	recorder record.EventRecorder
}

var _ events.EventRecorder = coreEventRecorder{}

// Eventf implements events.EventRecorder. Core events have no related object and no action.
func (r coreEventRecorder) Eventf(
	regarding runtime.Object,
	_ runtime.Object,
	eventType string,
	reason string,
	_ string,
	note string,
	args ...any,
) {
	r.recorder.Eventf(regarding, eventType, reason, note, args...)
}
