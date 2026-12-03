package inventory

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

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

// newRequestAuthenticator builds the request authenticator for the inventory
// API from the same configuration the apiserver's OIDC authenticator uses
// (see applyAuth in pkg/server and pkg/libkapi/auth):
//
//   - auth disabled (development mode): every request is allowed, matching
//     the rest of the apiserver.
//   - auth enabled with OIDC configured: bearer tokens are validated against
//     the configured issuer with the same claim rules as the apiserver
//     (the aud claim must equal the client ID, RS256 signatures only).
//   - auth enabled without OIDC: fail closed, every request is rejected.
func newRequestAuthenticator(ctx context.Context, cfg *config.KommodityConfig) (authenticator.Request, error) {
	if !cfg.AuthConfig.Apply {
		return allowAllAuthenticator{}, nil
	}

	oidcConfig := cfg.AuthConfig.OIDCConfig
	if oidcConfig == nil {
		return denyAllAuthenticator{}, nil
	}

	resolved, err := auth.Resolve(ctx, []auth.Option{
		auth.WithOIDC(auth.OIDCConfig{
			IssuerURL:     oidcConfig.IssuerURL,
			ClientID:      oidcConfig.ClientID,
			UsernameClaim: oidcConfig.UsernameClaim,
			GroupsClaim:   oidcConfig.GroupsClaim,
		}),
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		return nil, fmt.Errorf("failed to resolve oidc authenticator: %w", err)
	}

	if resolved.OIDCAuthenticator == nil {
		return nil, fmt.Errorf("%w", ErrNoOIDCAuthenticator)
	}

	return resolved.OIDCAuthenticator, nil
}
