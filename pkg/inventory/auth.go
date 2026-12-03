package inventory

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/libkapi/auth"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
)

// allowAllAuthenticator allows every request, mirroring the apiserver's
// behaviour when auth is disabled (development mode).
type allowAllAuthenticator struct{}

func (allowAllAuthenticator) AuthenticateRequest(_ *http.Request) (*authenticator.Response, bool, error) {
	return &authenticator.Response{
		User: &user.DefaultInfo{
			Name:   user.Anonymous,
			Groups: []string{user.AllUnauthenticated},
		},
	}, true, nil
}

// denyAllAuthenticator rejects every request. Used when auth is enabled but
// no OIDC issuer is configured: ServiceAccount tokens cannot be validated
// here (the signing key lives inside the apiserver), so fail closed.
type denyAllAuthenticator struct{}

func (denyAllAuthenticator) AuthenticateRequest(_ *http.Request) (*authenticator.Response, bool, error) {
	return nil, false, nil
}

// lazyOIDCAuthenticator resolves the OIDC authenticator on the first
// request instead of at boot, so the server always starts even when the
// issuer is unreachable or the configuration is invalid; resolution
// failures surface as authentication errors (401) and are retried on the
// next request.
type lazyOIDCAuthenticator struct {
	resolve func() (authenticator.Request, error)

	mu    *sync.Mutex
	inner authenticator.Request
}

func (l *lazyOIDCAuthenticator) AuthenticateRequest(
	request *http.Request,
) (*authenticator.Response, bool, error) {
	l.mu.Lock()

	if l.inner == nil {
		inner, err := l.resolve()
		if err != nil {
			l.mu.Unlock()

			return nil, false, fmt.Errorf("failed to resolve oidc authenticator: %w", err)
		}

		l.inner = inner
	}

	inner := l.inner
	l.mu.Unlock()

	response, authenticated, err := inner.AuthenticateRequest(request)
	if err != nil {
		return nil, false, fmt.Errorf("failed to authenticate: %w", err)
	}

	return response, authenticated, nil
}

// newRequestAuthenticator builds the request authenticator for the inventory
// API from the same configuration the apiserver's OIDC authenticator uses
// (see applyAuth in pkg/server and pkg/libkapi/auth). It never fails:
//
//   - auth disabled (development mode): every request is allowed, matching
//     the rest of the apiserver.
//   - auth enabled with OIDC configured: bearer tokens are validated against
//     the configured issuer with the same claim rules as the apiserver
//     (the aud claim must equal the client ID, RS256 signatures only),
//     resolved lazily on the first request.
//   - auth enabled without OIDC: fail closed, every request is rejected —
//     ServiceAccount tokens cannot be validated here (the signing key lives
//     inside the apiserver).
func newRequestAuthenticator(ctx context.Context, cfg *config.KommodityConfig) authenticator.Request {
	if !cfg.AuthConfig.Apply {
		return allowAllAuthenticator{}
	}

	oidcConfig := cfg.AuthConfig.OIDCConfig
	if oidcConfig == nil {
		return denyAllAuthenticator{}
	}

	return &lazyOIDCAuthenticator{
		resolve: func() (authenticator.Request, error) {
			resolved, err := auth.Resolve(ctx, []auth.Option{
				auth.WithOIDC(auth.OIDCConfig{
					IssuerURL:     oidcConfig.IssuerURL,
					ClientID:      oidcConfig.ClientID,
					UsernameClaim: oidcConfig.UsernameClaim,
					GroupsClaim:   oidcConfig.GroupsClaim,
				}),
			}, slog.New(slog.DiscardHandler))
			if err != nil {
				return nil, fmt.Errorf("failed to resolve oidc options: %w", err)
			}

			return resolved.OIDCAuthenticator, nil
		},
		mu: &sync.Mutex{},
	}
}
