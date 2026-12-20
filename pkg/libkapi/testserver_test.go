package libkapi_test

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	restclient "k8s.io/client-go/rest"

	"github.com/kommodity-io/kommodity/pkg/libkapi"
)

const testServerShutdownTimeout = 10 * time.Second

// startTestServer builds and starts a libkapi Server on a free address,
// backed by a fresh in-process sqlite Kine instance, waits for it to report
// healthy, and returns an (unauthenticated) rest config pointing at it.
// opts are applied after the address, storage, and logger options.
func startTestServer(t *testing.T, dbName string, opts ...libkapi.Option) *restclient.Config {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	addr := libkapi.FreeAddr(t)
	dbPath := filepath.Join(t.TempDir(), dbName)

	allOpts := append([]libkapi.Option{
		libkapi.WithAddr(addr),
		libkapi.WithStorage("sqlite://" + dbPath),
		libkapi.WithLogger(slog.Default()),
	}, opts...)

	server, err := libkapi.New(ctx, allOpts...)
	require.NoError(t, err)

	go func() {
		_ = server.ListenAndServe(ctx)
	}()

	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), testServerShutdownTimeout)
		defer shutdownCancel()

		_ = server.Shutdown(shutdownCtx)
	})

	baseURL := "http://" + addr

	libkapi.WaitForHealthz(t, baseURL+"/healthz")

	return &restclient.Config{Host: baseURL}
}

// staticTokenAuthenticator authenticates requests carrying exactly
// "Authorization: Bearer <token>" as info, and leaves every other request to
// the rest of the authenticator chain.
func staticTokenAuthenticator(token string, info *user.DefaultInfo) libkapi.Authenticator {
	return authenticator.RequestFunc(func(req *http.Request) (*authenticator.Response, bool, error) {
		if req.Header.Get("Authorization") != "Bearer "+token {
			return nil, false, nil
		}

		return &authenticator.Response{User: info}, true, nil
	})
}
