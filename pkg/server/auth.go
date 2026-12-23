package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/kommodity-io/kommodity/pkg/config"
	libkapiauth "github.com/kommodity-io/kommodity/pkg/libkapi/auth"
	"github.com/kommodity-io/kommodity/pkg/storage/selfsubjectaccessreviews"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/apis/apiserver"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	bearertoken "k8s.io/apiserver/pkg/authentication/request/bearertoken"
	authunion "k8s.io/apiserver/pkg/authentication/request/union"
	"k8s.io/apiserver/pkg/authentication/user"
	auth "k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/authorization/authorizerfactory"
	authzunion "k8s.io/apiserver/pkg/authorization/union"
	genericapiserver "k8s.io/apiserver/pkg/server"
	oidc "k8s.io/apiserver/plugin/pkg/authenticator/token/oidc"
	"k8s.io/client-go/kubernetes"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	restclient "k8s.io/client-go/rest"
	"k8s.io/kubernetes/pkg/serviceaccount"
	upstreamrbac "k8s.io/kubernetes/plugin/pkg/auth/authorizer/rbac"
)

const (
	systemPrivilegedGroup      = "system:masters"
	systemServiceAccountsGroup = "system:serviceaccounts"
)

// healthPaths returns endpoints that must be accessible without authentication
// to support liveness, readiness, and health probes.
func healthPaths() []string {
	return []string{"/livez", "/readyz", "/healthz"}
}

// serviceAccountTokenGetter implements serviceaccount.ServiceAccountTokenGetter
// to validate that ServiceAccounts and Secrets exist in Kommodity.
type serviceAccountTokenGetter struct {
	client kubernetes.Interface
}

func newServiceAccountTokenGetter(config *restclient.Config) (*serviceAccountTokenGetter, error) {
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	return &serviceAccountTokenGetter{client: client}, nil
}

func (g *serviceAccountTokenGetter) GetServiceAccount(
	ctx context.Context,
	namespace string,
	name string,
) (*corev1.ServiceAccount, error) {
	serviceAccount, err := g.client.CoreV1().
		ServiceAccounts(namespace).
		Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get service account %s/%s: %w", namespace, name, err)
	}

	return serviceAccount, nil
}

func (g *serviceAccountTokenGetter) GetPod(_ context.Context, _, _ string) (*corev1.Pod, error) {
	// Pods are not stored in Kommodity, return not found
	return nil, fmt.Errorf("%w: pods", ErrNotSupportedInKommodity)
}

func (g *serviceAccountTokenGetter) GetSecret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	secret, err := g.client.CoreV1().
		Secrets(namespace).
		Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get secret %s/%s: %w", namespace, name, err)
	}

	return secret, nil
}

func (g *serviceAccountTokenGetter) GetNode(_ context.Context, _ string) (*corev1.Node, error) {
	// Nodes are not stored in Kommodity, return not found
	return nil, fmt.Errorf("%w: node", ErrNotSupportedInKommodity)
}

type secretsGetter struct {
	client kubernetes.Interface
}

func (s *secretsGetter) Secrets(namespace string) corev1client.SecretInterface {
	return s.client.CoreV1().Secrets(namespace)
}

type anonymousReqAuth struct{}

func (anonymousReqAuth) AuthenticateRequest(_ *http.Request) (*authenticator.Response, bool, error) {
	return &authenticator.Response{
		User: &user.DefaultInfo{
			Name:   user.Anonymous,                    // "system:anonymous"
			Groups: []string{user.AllUnauthenticated}, // "system:unauthenticated"
		},
	}, true, nil
}

type adminAuthorizer struct {
	cfg *config.KommodityConfig
}

//nolint:cyclop // Function complexity is acceptable for this authorizer.
func (a adminAuthorizer) Authorize(_ context.Context, attrs auth.Attributes) (auth.Decision, string, error) {
	if !a.cfg.AuthConfig.Apply {
		return auth.DecisionAllow, "allowed: auth is disabled", nil
	}

	// Allow health check endpoints for all users (including anonymous)
	path := attrs.GetPath()
	for _, healthPath := range healthPaths() {
		if !attrs.IsResourceRequest() && (path == healthPath || strings.HasPrefix(path, healthPath+"/")) {
			return auth.DecisionAllow, "allowed: health check endpoint", nil
		}
	}

	user := attrs.GetUser()
	if user == nil {
		// no user — probably unauthenticated
		return auth.DecisionDeny, "no user in attributes", nil
	}

	adminGroup := a.cfg.AuthConfig.AdminGroup
	if adminGroup == "" {
		return auth.DecisionDeny,
			"forbidden: no admin group configured",
			ErrNoAdminGroupConfigured
	}

	if slices.Contains(user.GetGroups(), systemPrivilegedGroup) {
		return auth.DecisionAllow, "allowed: user is in system:masters group", nil
	}

	if slices.Contains(user.GetGroups(), adminGroup) {
		return auth.DecisionAllow, "allowed: user is in admin group", nil
	}

	// Allow authenticated ServiceAccounts (e.g., cluster autoscaler)
	if slices.Contains(user.GetGroups(), systemServiceAccountsGroup) {
		return auth.DecisionAllow, "allowed: user is an authenticated service account", nil
	}

	return auth.DecisionDeny, "forbidden: user is not in admin group, system:masters group, or a service account", nil
}

// NewSelfSubjectAccessReviewREST creates a new REST storage for SelfSubjectAccessReview.
func NewSelfSubjectAccessReviewREST(authorizer auth.Authorizer) *selfsubjectaccessreviews.SelfSubjectAccessReviewREST {
	return &selfsubjectaccessreviews.SelfSubjectAccessReviewREST{
		Authorizer: authorizer,
	}
}

//nolint:funlen
func applyAuth(ctx context.Context, cfg *config.KommodityConfig,
	config *genericapiserver.RecommendedConfig, signingKey serviceaccount.PublicKeysGetter,
) (*libkapiauth.RBACListerSource, error) {
	if !cfg.AuthConfig.Apply {
		config.Authentication.Authenticator = authunion.New(anonymousReqAuth{})
		config.Authorization.Authorizer = authorizerfactory.NewAlwaysAllowAuthorizer()

		return &libkapiauth.RBACListerSource{}, nil
	}

	// Set up ServiceAccount token authenticator using the persisted signing key
	saAuthenticator, err := setupServiceAccountAuth(config, signingKey)
	if err != nil {
		return nil, fmt.Errorf("failed to setup serviceaccount authenticator: %w", err)
	}

	bearerSA := bearertoken.New(saAuthenticator)

	// Build list of authenticators - ServiceAccount first, then OIDC if configured
	authenticators := []authenticator.Request{bearerSA}

	oidcConfig := cfg.AuthConfig.OIDCConfig
	if oidcConfig != nil {
		prefix := ""

		jwtAuthenticator := apiserver.JWTAuthenticator{
			Issuer: apiserver.Issuer{
				URL:       oidcConfig.IssuerURL,
				Audiences: []string{oidcConfig.ClientID},
			},
			ClaimMappings: apiserver.ClaimMappings{
				Username: apiserver.PrefixedClaimOrExpression{
					Claim:  oidcConfig.UsernameClaim,
					Prefix: &prefix,
				},
				Groups: apiserver.PrefixedClaimOrExpression{
					Claim:  oidcConfig.GroupsClaim,
					Prefix: &prefix,
				},
			},
			ClaimValidationRules: []apiserver.ClaimValidationRule{
				{
					Claim:         "aud",
					RequiredValue: oidcConfig.ClientID,
				},
			},
		}

		oidcAuth, err := oidc.New(ctx, oidc.Options{
			JWTAuthenticator:     jwtAuthenticator,
			SupportedSigningAlgs: []string{"RS256"},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to setup oidc authenticator: %w", err)
		}

		bearerOIDC := bearertoken.New(oidcAuth)
		authenticators = append(authenticators, bearerOIDC)

		config.Authentication.APIAudiences = authenticator.Audiences(jwtAuthenticator.Issuer.Audiences)
	}

	// Always add anonymous authenticator as fallback
	authenticators = append(authenticators, anonymousReqAuth{})

	// Real RBAC first (purely additive — never a terminal deny), the
	// admin-group authorizer as the fallback: a ClusterRoleBinding grants
	// scoped access without admin. The listers are installed after the
	// shared informer factory exists; until then RBAC reads as no-match.
	rbacSource := &libkapiauth.RBACListerSource{}
	rbacAuthorizer := upstreamrbac.New(rbacSource, rbacSource, rbacSource, rbacSource)

	authorizer, err := authzunion.New(
		authzunion.NamedAuthorizer{AuthorizerName: "rbac", Authorizer: rbacAuthorizer},
		authzunion.NamedAuthorizer{AuthorizerName: "admin", Authorizer: &adminAuthorizer{cfg: cfg}},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build authorizer union: %w", err)
	}

	config.Authorization.Authorizer = authorizer

	config.Authentication.Authenticator = authunion.New(authenticators...)

	return rbacSource, nil
}

// setupServiceAccountAuth creates a ServiceAccount token authenticator using the provided signing key.
// It validates that the ServiceAccount and Secret referenced in the token actually exist in Kommodity.
// The public keys are looked up on every request, so a regenerated signing key takes effect immediately.
func setupServiceAccountAuth(
	config *genericapiserver.RecommendedConfig, keysGetter serviceaccount.PublicKeysGetter,
) (authenticator.Token, error) {
	// Create a ServiceAccount token getter to validate SA and Secret exist in Kommodity
	saGetter, err := newServiceAccountTokenGetter(config.LoopbackClientConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create service account token getter: %w", err)
	}

	// Create a secrets getter for the validator
	secretsGet := &secretsGetter{client: saGetter.client}

	// Create a legacy validator WITH ServiceAccount/Secret lookup enabled
	// This validates that:
	// 1. The ServiceAccount exists in Kommodity
	// 2. The Secret referenced in the token exists
	// 3. The Secret is associated with the ServiceAccount
	validator, err := serviceaccount.NewLegacyValidator(true, saGetter, secretsGet)
	if err != nil {
		return nil, fmt.Errorf("failed to create legacy validator: %w", err)
	}

	// Create the ServiceAccount token authenticator
	// serviceaccount.LegacyIssuer is "kubernetes/serviceaccount"
	saAuth := serviceaccount.JWTTokenAuthenticator(
		[]string{serviceaccount.LegacyIssuer},
		keysGetter,
		nil, // no audience validation for legacy tokens
		validator,
	)

	return saAuth, nil
}

// ConditionsAwareAuthorize implements authorizer.Authorizer for an authorizer
// that is not conditions-aware.
func (a adminAuthorizer) ConditionsAwareAuthorize(
	ctx context.Context,
	attrs auth.Attributes,
) auth.ConditionsAwareDecision {
	return auth.ConditionsAwareDecisionFromParts(a.Authorize(ctx, attrs))
}

// EvaluateConditions implements authorizer.Authorizer; conditions are never returned, so none can be evaluated.
func (a adminAuthorizer) EvaluateConditions(
	_ context.Context,
	_ auth.ConditionsAwareDecision,
	_ auth.ConditionsData,
) (auth.Decision, string, error) {
	return auth.DecisionDeny, "", auth.ErrorConditionEvaluationNotSupported
}

// GetValidatingWebhookConfiguration is not supported: tokens bound to webhook configurations are not issued.
func (g *serviceAccountTokenGetter) GetValidatingWebhookConfiguration(
	_ context.Context,
	_ string,
) (*admissionregistrationv1.ValidatingWebhookConfiguration, error) {
	return nil, fmt.Errorf("%w: validatingwebhookconfigurations", ErrNotSupportedInKommodity)
}

// GetMutatingWebhookConfiguration is not supported: tokens bound to webhook configurations are not issued.
func (g *serviceAccountTokenGetter) GetMutatingWebhookConfiguration(
	_ context.Context,
	_ string,
) (*admissionregistrationv1.MutatingWebhookConfiguration, error) {
	return nil, fmt.Errorf("%w: mutatingwebhookconfigurations", ErrNotSupportedInKommodity)
}
