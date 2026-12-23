//nolint:testpackage // white-box test exercises an unexported post-start hook
package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	genericapiserver "k8s.io/apiserver/pkg/server"
)

// TestControllersWaitForCRDs: the hook gets no server config, so it would
// panic if it went past the wait before the CRDs are ready.
func TestControllersWaitForCRDs(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), testEventuallyTick)
	defer cancel()

	hook := startControllerManagersHook(nil, nil, nil, nil, make(chan struct{}))

	err := hook(genericapiserver.PostStartHookContext{Context: ctx})
	require.ErrorIs(t, err, ErrStoppedWaitingForCRDs)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
