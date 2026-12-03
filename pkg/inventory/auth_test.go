package inventory //nolint:testpackage // exercises the unexported newRequestAuthenticator modes

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/libkapi/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	bearertoken "k8s.io/apiserver/pkg/authentication/request/bearertoken"
	oidc "k8s.io/apiserver/plugin/pkg/authenticator/token/oidc"
)

const (
	testIssuerClientID = "inventory-audience"
	testKeyID          = "test-key-1"
)

// startTestOIDCIssuer spins up a minimal TLS OIDC issuer serving discovery and
// a JWKS with the given key, so the real apiserver OIDC token validation can
// be exercised end to end.
func startTestOIDCIssuer(t *testing.T, signingKey *rsa.PrivateKey, keyID string) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()

	// The issuer URL is only known once the server listens; the handlers run
	// after the assignment below.
	var server *httptest.Server

	mux.HandleFunc("/.well-known/openid-configuration", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")

		_ = json.NewEncoder(writer).Encode(map[string]string{
			"issuer":   server.URL,
			"jwks_uri": server.URL + "/keys",
		})
	})

	mux.HandleFunc("/keys", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")

		_ = json.NewEncoder(writer).Encode(map[string]any{
			"keys": []map[string]string{{
				"kty": "RSA",
				"kid": keyID,
				"use": "sig",
				"alg": "RS256",
				"n":   base64.RawURLEncoding.EncodeToString(signingKey.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(signingKey.PublicKey.E)).Bytes()),
			}},
		})
	})

	server = httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)

	return server
}

// mintTestToken signs an RS256 JWT with the given audience.
func mintTestToken(
	signingKey *rsa.PrivateKey,
	keyID string,
	issuer string,
	audience string,
) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":   issuer,
		"aud":   audience,
		"sub":   "user@example.com",
		"email": "user@example.com",
		"exp":   time.Now().Add(time.Hour).Unix(),
	})
	token.Header["kid"] = keyID

	signed, err := token.SignedString(signingKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign test token: %w", err)
	}

	return signed, nil
}

func TestNewRequestAuthenticatorModes(t *testing.T) {
	t.Parallel()

	// Auth disabled: development mode allows everything, like the apiserver.
	allowAuth := newRequestAuthenticator(context.Background(), &config.KommodityConfig{
		AuthConfig: &config.AuthConfig{Apply: false},
	})

	request := httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "/inventory/clusters", nil,
	)

	_, authenticated, authErr := allowAuth.AuthenticateRequest(request)
	require.NoError(t, authErr)
	assert.True(t, authenticated)

	// Auth enabled without OIDC: fail closed.
	denyAuth := newRequestAuthenticator(context.Background(), &config.KommodityConfig{
		AuthConfig: &config.AuthConfig{Apply: true, OIDCConfig: nil},
	})

	denyRequest := httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "/inventory/clusters", nil,
	)

	_, authenticated, authErr = denyAuth.AuthenticateRequest(denyRequest)
	require.NoError(t, authErr)
	assert.False(t, authenticated)
}

// TestLazyOIDCAuthenticatorResolution proves resolution happens per request
// and its failures are not cached: an invalid issuer fails every request,
// while a well-formed configuration resolves without error.
func TestLazyOIDCAuthenticatorResolution(t *testing.T) {
	t.Parallel()

	// An http issuer never resolves: the apiserver OIDC plugin requires
	// https. The failure surfaces on the request, not at construction, and
	// is retried (not cached).
	invalidAuth := newRequestAuthenticator(context.Background(), &config.KommodityConfig{
		AuthConfig: &config.AuthConfig{
			Apply: true,
			OIDCConfig: &config.OIDCConfig{
				IssuerURL: "http://issuer.example",
				ClientID:  testIssuerClientID,
			},
		},
	})

	request := httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "/inventory/clusters", nil,
	)

	_, authenticated, authErr := invalidAuth.AuthenticateRequest(request)
	require.Error(t, authErr)
	require.ErrorContains(t, authErr, "URL scheme must be https")
	assert.False(t, authenticated)

	_, authenticated, authErr = invalidAuth.AuthenticateRequest(request)
	require.Error(t, authErr)
	assert.False(t, authenticated)

	// A well-formed https configuration resolves lazily without contacting
	// the issuer (the plugin fetches discovery on first token validation):
	// the bearer-token authenticator rejects the tokenless request, but
	// without a resolution error.
	validAuth := newRequestAuthenticator(context.Background(), &config.KommodityConfig{
		AuthConfig: &config.AuthConfig{
			Apply: true,
			OIDCConfig: &config.OIDCConfig{
				IssuerURL: "https://issuer.example",
				ClientID:  testIssuerClientID,
			},
		},
	})

	_, authenticated, authErr = validAuth.AuthenticateRequest(request)
	require.NoError(t, authErr)
	assert.False(t, authenticated)
}

// newTestOIDCRequestAuth wires the real apiserver OIDC authenticator against
// the test issuer, with the same JWTAuthenticator mapping the inventory
// authenticator uses.
func newTestOIDCRequestAuth(t *testing.T) (authenticator.Request, *rsa.PrivateKey, string) {
	t.Helper()

	signingKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	issuer := startTestOIDCIssuer(t, signingKey, testKeyID)

	jwtAuthenticator := auth.BuildJWTAuthenticator(auth.OIDCConfig{
		IssuerURL:     issuer.URL,
		ClientID:      testIssuerClientID,
		UsernameClaim: "email",
		GroupsClaim:   "groups",
	})

	oidcAuth, err := oidc.New(t.Context(), oidc.Options{
		JWTAuthenticator:     jwtAuthenticator,
		SupportedSigningAlgs: []string{"RS256"},
		Client: &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test issuer uses a self-signed certificate
			},
		},
	})
	require.NoError(t, err)

	return bearertoken.New(oidcAuth), signingKey, issuer.URL
}

// TestOIDCTokenValidation exercises the real apiserver OIDC token validation
// with the same JWTAuthenticator mapping the inventory authenticator uses:
// a valid bearer token authenticates with the mapped identity, a missing or
// wrong-audience token does not.
func TestOIDCTokenValidation(t *testing.T) {
	t.Parallel()

	requestAuth, signingKey, issuerURL := newTestOIDCRequestAuth(t)

	// Valid token: accepted, with the mapped identity. The OIDC plugin
	// initializes its verifier asynchronously, so poll until it is ready.
	validToken, err := mintTestToken(signingKey, testKeyID, issuerURL, testIssuerClientID)
	require.NoError(t, err)

	var response *authenticator.Response

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/inventory/clusters", nil)
		request.Header.Set("Authorization", "Bearer "+validToken)

		var authenticated bool

		var authErr error

		response, authenticated, authErr = requestAuth.AuthenticateRequest(request)
		assert.NoError(collect, authErr)
		assert.True(collect, authenticated)
		assert.NotNil(collect, response)
	}, 10*time.Second, 50*time.Millisecond, "oidc authenticator did not initialize")

	require.NotNil(t, response)

	assert.Equal(t, "user@example.com", response.User.GetName())

	// No token: rejected.
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/inventory/clusters", nil)

	_, authenticated, authErr := requestAuth.AuthenticateRequest(request)
	require.NoError(t, authErr)
	assert.False(t, authenticated)

	// Token for a different audience: rejected. The verifier returns an
	// error for an audience mismatch; the handler maps any authentication
	// error to 401.
	wrongAudienceToken, err := mintTestToken(signingKey, testKeyID, issuerURL, "some-other-audience")
	require.NoError(t, err)

	request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/inventory/clusters", nil)
	request.Header.Set("Authorization", "Bearer "+wrongAudienceToken)

	_, authenticated, authErr = requestAuth.AuthenticateRequest(request)
	require.Error(t, authErr)
	require.ErrorContains(t, authErr, "expected audience")
	assert.False(t, authenticated)
}
