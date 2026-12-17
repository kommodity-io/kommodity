package libkapi_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	restclient "k8s.io/client-go/rest"

	"github.com/kommodity-io/kommodity/pkg/libkapi"
)

const (
	// readyzBlockedWindow is how long the test watches /readyz stay unready
	// while a post-start hook is blocked.
	readyzBlockedWindow   = 2 * time.Second
	readyzPollInterval    = 100 * time.Millisecond
	readyzReadyTimeout    = 10 * time.Second
	postStartHooksCheckID = "[-]libkapi-post-start-hooks"
)

// TestReadyzWaitsForPostStartHooks checks that /readyz reports not ready -
// naming the failing check - for as long as a WithPostStartHook is still
// running, and ready once it returns, while /healthz is unaffected.
func TestReadyzWaitsForPostStartHooks(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})

	restConfig := startTestServer(t, "readyz-hooks.db",
		libkapi.WithPostStartHook(func(ctx context.Context, _ *restclient.Config) error {
			select {
			case <-release:
			case <-ctx.Done():
			}

			return nil
		}))

	readyzURL := restConfig.Host + "/readyz?verbose"

	deadline := time.Now().Add(readyzBlockedWindow)
	for time.Now().Before(deadline) {
		status, body := httpGetStatus(t, readyzURL)
		require.NotEqual(t, http.StatusOK, status, "/readyz must not be ready while a post-start hook is running")
		assert.Contains(t, body, postStartHooksCheckID)

		time.Sleep(readyzPollInterval)
	}

	healthzStatus, _ := httpGetStatus(t, restConfig.Host+"/healthz")
	assert.Equal(t, http.StatusOK, healthzStatus, "/healthz must not wait for post-start hooks")

	close(release)

	require.Eventually(t, func() bool {
		status, _ := httpGetStatus(t, readyzURL)

		return status == http.StatusOK
	}, readyzReadyTimeout, readyzPollInterval, "/readyz never became ready after the post-start hook returned")
}

func httpGetStatus(t *testing.T, url string) (int, string) {
	t.Helper()

	resp, err := http.Get(url) //nolint:noctx,gosec // test helper polling our own freshly started server
	require.NoError(t, err)

	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, string(body)
}
