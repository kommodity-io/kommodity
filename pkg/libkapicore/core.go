// Package libkapicore runs Kommodity's API server on pkg/libkapi - see
// docs/prds/0001-migrate-core-to-libkapi.md.
package libkapicore

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	"go.uber.org/zap/exp/zapslog"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"

	kommodityv1alpha1 "github.com/kommodity-io/kommodity/apis/v1alpha1"
	attestationserver "github.com/kommodity-io/kommodity/pkg/attestation"
	"github.com/kommodity-io/kommodity/pkg/auditlog"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/kms"
	"github.com/kommodity-io/kommodity/pkg/libkapi"
	"github.com/kommodity-io/kommodity/pkg/logging"
	metadataserver "github.com/kommodity-io/kommodity/pkg/metadata"
	"github.com/kommodity-io/kommodity/pkg/provider"
	uiserver "github.com/kommodity-io/kommodity/pkg/ui"
)

const (
	// signingKeySecretName is the ServiceAccount signing key Secret (in
	// config.KommodityNamespace) Kommodity has always used, so tokens issued
	// before the move to libkapi stay valid.
	signingKeySecretName = "service-account-signing-key"
	// tokenSecretsNamespace is where ServiceAccount token Secrets are
	// rotated when the signing key changes.
	tokenSecretsNamespace = "kube-system"
)

// New builds Kommodity's API server on libkapi. Kine must already be running
// at cfg.KineURI, with pkg/kine's key migration applied, before it is
// called.
//
// On top of libkapi it serves the UI, attestation, and metadata endpoints and
// the KMS gRPC service on the same port, applies the provider CRDs and
// webhook configurations once the server is listening, and then runs
// Kommodity's controller manager.
func New(ctx context.Context, cfg *config.KommodityConfig) (*libkapi.Server, error) {
	logger := logging.FromContext(ctx)

	providerCache, err := provider.NewProviderCache(runtime.NewScheme())
	if err != nil {
		return nil, fmt.Errorf("failed to create provider cache: %w", err)
	}

	err = providerCache.LoadCache(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to load provider cache: %w", err)
	}

	controllerScheme, err := newControllerScheme()
	if err != nil {
		return nil, err
	}

	opts := []libkapi.Option{
		libkapi.WithAddr(":" + strconv.Itoa(cfg.ServerPort)),
		libkapi.WithStorage(cfg.KineURI),
		libkapi.WithLogger(slog.New(zapslog.NewHandler(logger.Core()))),
		libkapi.WithSystemNamespace(config.KommodityNamespace),
		libkapi.WithAdmissionPlugins(libkapi.AdmissionPluginNamespaceLifecycle),
		libkapi.WithServiceAccount(serviceAccountConfig()),
		libkapi.WithServerFactory(uiserver.NewServerFactory(ctx, cfg)),
		libkapi.WithServerFactory(attestationserver.NewServerFactory(cfg)),
		libkapi.WithServerFactory(metadataserver.NewServerFactory(cfg)),
		libkapi.WithServerFactory(kms.NewServerFactory(cfg)),
		libkapi.WithPostStartHook(newBootstrapHook(logger, cfg, providerCache)),
		libkapi.WithController(&controllers{logger: logger, cfg: cfg, scheme: controllerScheme}),
	}

	opts = append(opts, authorizationOptions(cfg)...)

	auditOpts, err := auditOptions(ctx, cfg)
	if err != nil {
		return nil, err
	}

	opts = append(opts, auditOpts...)

	server, err := libkapi.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to build libkapi server: %w", err)
	}

	return server, nil
}

// serviceAccountConfig always enables ServiceAccount tokens, even with
// authentication disabled, and persists the signing key in Kommodity's
// existing Secret.
func serviceAccountConfig() libkapi.ServiceAccountConfig {
	return libkapi.ServiceAccountConfig{
		KeyPersistence: &libkapi.KeyPersistenceConfig{
			Namespace:             config.KommodityNamespace,
			SecretName:            signingKeySecretName,
			TokenSecretsNamespace: tokenSecretsNamespace,
		},
	}
}

// authorizationOptions: with authentication disabled every request is
// allowed. Otherwise RBAC rules are evaluated first, so a RoleBinding or
// ClusterRoleBinding grants scoped access, with the admin group,
// system:masters, ServiceAccounts, and health checks allowed as the
// fallback; OIDC tokens are accepted if an issuer is configured.
func authorizationOptions(cfg *config.KommodityConfig) []libkapi.Option {
	if !cfg.AuthConfig.Apply {
		return nil
	}

	opts := []libkapi.Option{
		libkapi.WithRBACAuthorizer(libkapi.RBACAuthorizerConfig{AdminGroups: cfg.AuthConfig.AdminGroup}),
	}

	oidcConfig := cfg.AuthConfig.OIDCConfig
	if oidcConfig != nil {
		opts = append(opts, libkapi.WithOIDC(libkapi.OIDCConfig{
			IssuerURL:     oidcConfig.IssuerURL,
			ClientID:      oidcConfig.ClientID,
			UsernameClaim: oidcConfig.UsernameClaim,
			GroupsClaim:   oidcConfig.GroupsClaim,
		}))
	}

	return opts
}

func auditOptions(ctx context.Context, cfg *config.KommodityConfig) ([]libkapi.Option, error) {
	if !cfg.AuditEnabled {
		return nil, nil
	}

	policy, err := auditlog.Policy(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to load audit policy: %w", err)
	}

	return []libkapi.Option{
		libkapi.WithAudit(libkapi.AuditConfig{Policy: policy, Writer: auditlog.NewWriter(ctx)}),
	}, nil
}

// newControllerScheme registers the types Kommodity's controllers work with:
// the standard Kubernetes groups, CRDs, APIServices, every provider, and
// Kommodity's own ClusterInfo.
func newControllerScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()

	addFuncs := []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		apiextensionsv1.AddToScheme,
		apiregistrationv1.AddToScheme,
		provider.AddAllProvidersToScheme,
		kommodityv1alpha1.AddToScheme,
	}

	for _, add := range addFuncs {
		err := add(scheme)
		if err != nil {
			return nil, fmt.Errorf("failed to build controller scheme: %w", err)
		}
	}

	return scheme, nil
}
