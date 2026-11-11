// Package api provides HTTP API handlers for the Kommodity UI.
package api

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"github.com/kommodity-io/kommodity/pkg/config"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

//go:embed clusterconfig.tmpl
var clusterConfigFS embed.FS

//go:embed kommodityconfig.tmpl
var kommodityConfigFS embed.FS

type oidcKubeConfig struct {
	*api.Config
	config.OIDCConfig

	BaseURL               string
	InstanceName          string
	InsecureSkipTLSVerify bool
}

func (o *oidcKubeConfig) renderToString(templateFS embed.FS, templateName string) (string, error) {
	var buf bytes.Buffer

	funcs := sprig.FuncMap()
	funcs["b64encBytes"] = func(b []byte) string {
		return base64.StdEncoding.EncodeToString(b)
	}

	tpl, err := template.New("kubeconfig").
		Funcs(funcs).
		ParseFS(templateFS, templateName)
	if err != nil {
		return "", fmt.Errorf("failed to parse kubeconfig template: %w", err)
	}

	err = tpl.ExecuteTemplate(&buf, templateName, o)
	if err != nil {
		return "", fmt.Errorf("failed to execute kubeconfig template: %w", err)
	}

	return buf.String(), nil
}

// GetKommodityKubeConfig returns the Kommodity kubeconfig as a string.
func GetKommodityKubeConfig(cfg *config.KommodityConfig) (string, error) {
	oidcCfg := &oidcKubeConfig{
		BaseURL:               cfg.BaseURL,
		InstanceName:          cfg.InstanceName,
		InsecureSkipTLSVerify: cfg.DevelopmentMode,
		Config:                nil,
	}

	if cfg.AuthConfig.OIDCConfig != nil {
		oidcCfg.OIDCConfig = *cfg.AuthConfig.OIDCConfig
	}

	var buf bytes.Buffer

	funcs := sprig.FuncMap()
	funcs["b64encBytes"] = func(b []byte) string {
		return base64.StdEncoding.EncodeToString(b)
	}

	tpl, err := template.New("kubeconfig").
		Funcs(funcs).
		ParseFS(kommodityConfigFS, "kommodityconfig.tmpl")
	if err != nil {
		return "", fmt.Errorf("failed to parse kubeconfig template: %w", err)
	}

	err = tpl.ExecuteTemplate(&buf, "kommodityconfig.tmpl", oidcCfg)
	if err != nil {
		return "", fmt.Errorf("failed to execute kubeconfig template: %w", err)
	}

	return buf.String(), nil
}

// GetClusterKubeconfigContent retrieves the kubeconfig content for a cluster as a string.
// It applies the same logic as the API endpoint: returning raw kubeconfig in dev mode,
// or OIDC-enabled kubeconfig in production.
func GetClusterKubeconfigContent(
	ctx context.Context,
	cfg *config.KommodityConfig,
	clusterName string,
) (string, error) {
	kubeClient, err := kubernetes.NewForConfig(cfg.ClientConfig.LoopbackClientConfig)
	if err != nil {
		return "", fmt.Errorf("failed to create kube client: %w", err)
	}

	kubeConfigBytes, err := GetKubeConfig(ctx, clusterName, kubeClient)
	if err != nil {
		return "", fmt.Errorf("failed to get kubeconfig: %w", err)
	}

	// In development mode, return raw kubeconfig
	if cfg.DevelopmentMode {
		return string(kubeConfigBytes), nil
	}

	// If auth config application is disabled, return error
	if !cfg.AuthConfig.Apply {
		return "", ErrAuthConfigDisabled
	}

	// Load kubeconfig
	kubeConfig, err := clientcmd.Load(kubeConfigBytes)
	if err != nil {
		return "", fmt.Errorf("failed to load kubeconfig: %w", err)
	}

	// Fetch OIDC config from cluster
	oidcConfig, err := getOIDCConfigFromCluster(ctx, clusterName, DefaultNamespace, kubeClient)
	if err != nil {
		return "", fmt.Errorf("failed to get OIDC config: %w", err)
	}

	// Render OIDC-enabled kubeconfig
	oidcKubeconfig := &oidcKubeConfig{
		BaseURL:    cfg.BaseURL,
		Config:     kubeConfig,
		OIDCConfig: *oidcConfig,
	}

	return oidcKubeconfig.renderToString(clusterConfigFS, "clusterconfig.tmpl")
}

// GetKubeConfig returns the raw kubeconfig bytes from the cluster's
// "<cluster>-kubeconfig" secret in the cluster's namespace. CAPI creates the
// secret next to the Cluster CR, and secrets are keyed by namespace in
// storage, so it does not resolve from any other namespace. The kubeconfig
// carries admin credentials — callers must not expose it to clients.
func GetKubeConfig(
	ctx context.Context,
	clusterName string,
	kubeClient kubernetes.Interface,
) ([]byte, error) {
	secretName := clusterName + "-kubeconfig"

	secretAPI := kubeClient.CoreV1().Secrets(DefaultNamespace)

	secret, err := secretAPI.Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get kubeconfig secret: %w", err)
	}

	kubeConfigBytes, ok := secret.Data["value"]
	if !ok || kubeConfigBytes == nil {
		return nil, fmt.Errorf("%w: %s", ErrKubeConfigSecretIsEmpty, secretName)
	}

	return kubeConfigBytes, nil
}

// getOIDCConfigFromCluster fetches the machine config from the downstream Talos cluster
// and extracts OIDC configuration. Talos v1.14 structured configuration is checked
// first (KubeAuthenticationConfig jwt entries), falling back to legacy
// cluster.apiServer extraArgs for older configs.
func getOIDCConfigFromCluster(
	ctx context.Context,
	clusterName string,
	namespace string,
	kubeClient kubernetes.Interface,
) (*config.OIDCConfig, error) {
	provider, err := GetFirstMachineConfig(ctx, clusterName, namespace, kubeClient)
	if err != nil {
		return nil, fmt.Errorf("failed to get machine config: %w", err)
	}

	oidcConfig := getOIDCFromAuthenticationConfig(provider)
	if oidcConfig == nil {
		oidcConfig, err = getOIDCFromExtraArgs(provider)
		if err != nil {
			return nil, err
		}
	}

	// Client-side kubelogin flags (e.g. --oidc-extra-scope=...) are not apiserver
	// flags, so they cannot travel via the machine config. They are rendered by the
	// chart into a Secret in the management cluster (named "<clusterName>-oidc-client")
	// and read here.
	clientExtraFlags, err := getOIDCClientExtraFlags(ctx, clusterName, namespace, kubeClient)
	if err != nil {
		return nil, fmt.Errorf("failed to get OIDC client extra flags: %w", err)
	}

	oidcConfig.ClientExtraFlags = clientExtraFlags

	return oidcConfig, nil
}

// getOIDCFromAuthenticationConfig extracts OIDC settings from the structured
// KubeAuthenticationConfig document (Talos v1.14+). Returns nil when the
// document is absent or carries no JWT authenticator.
func getOIDCFromAuthenticationConfig(provider talosconfig.Provider) *config.OIDCConfig {
	authConfig := provider.K8sAuthenticationConfig()
	if authConfig == nil {
		return nil
	}

	jwts, _ := authConfig.Configuration()["jwt"].([]any)
	if len(jwts) == 0 {
		return nil
	}

	jwt, _ := jwts[0].(map[string]any)

	issuer, _ := jwt["issuer"].(map[string]any)

	issuerURL, _ := issuer["url"].(string)

	audiences, _ := issuer["audiences"].([]any)
	if issuerURL == "" || len(audiences) == 0 {
		return nil
	}

	clientID, _ := audiences[0].(string)
	if clientID == "" {
		return nil
	}

	oidcConfig := &config.OIDCConfig{
		IssuerURL: issuerURL,
		ClientID:  clientID,
	}

	claimMappings, _ := jwt["claimMappings"].(map[string]any)
	username, _ := claimMappings["username"].(map[string]any)

	if usernameClaim, ok := username["claim"].(string); ok {
		oidcConfig.UsernameClaim = usernameClaim
	}

	groups, _ := claimMappings["groups"].(map[string]any)

	if groupsClaim, ok := groups["claim"].(string); ok {
		oidcConfig.GroupsClaim = groupsClaim
	}

	return oidcConfig
}

// getOIDCFromExtraArgs extracts OIDC settings from the legacy
// KubeAPIServerConfig extraArgs (pre-v1.14 configs).
func getOIDCFromExtraArgs(provider talosconfig.Provider) (*config.OIDCConfig, error) {
	apiServer := provider.K8sAPIServerConfig()
	if apiServer == nil {
		return nil, ErrOIDCNotConfigured
	}

	extraArgs := apiServer.ExtraArgs()
	if extraArgs == nil {
		return nil, ErrOIDCNotConfigured
	}

	// Check if OIDC is configured
	issuerURL, hasIssuer := FirstExtraArg(extraArgs, "oidc-issuer-url")
	clientID, hasClientID := FirstExtraArg(extraArgs, "oidc-client-id")

	if !hasIssuer || !hasClientID {
		return nil, ErrOIDCNotConfigured
	}

	oidcConfig := &config.OIDCConfig{
		IssuerURL: issuerURL,
		ClientID:  clientID,
	}

	if usernameClaim, ok := FirstExtraArg(extraArgs, "oidc-username-claim"); ok {
		oidcConfig.UsernameClaim = usernameClaim
	}

	if groupsClaim, ok := FirstExtraArg(extraArgs, "oidc-groups-claim"); ok {
		oidcConfig.GroupsClaim = groupsClaim
	}

	return oidcConfig, nil
}

// FirstExtraArg returns the first value of an apiserver extraArg.
func FirstExtraArg(extraArgs map[string][]string, key string) (string, bool) {
	values, ok := extraArgs[key]
	if !ok || len(values) == 0 || values[0] == "" {
		return "", false
	}

	return values[0], true
}

// GetFirstMachineConfig reads the cluster's control plane bootstrap data
// secret and parses it with the talos configloader.
func GetFirstMachineConfig(
	ctx context.Context,
	clusterName string,
	namespace string,
	kubeClient kubernetes.Interface,
) (talosconfig.Provider, error) {
	machineConfigList, err := kubeClient.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "cluster.x-k8s.io/cluster-name=" + clusterName,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list machine config secrets: %w", err)
	}

	if len(machineConfigList.Items) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoMachineConfigSecret, clusterName)
	}

	machineConfigData := PickControlPlaneBootstrapData(machineConfigList.Items, clusterName)
	if machineConfigData == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoControlPlaneBootstrapData, clusterName)
	}

	provider, err := configloader.NewFromBytes(machineConfigData)
	if err != nil {
		return nil, fmt.Errorf("failed to load machine config: %w", err)
	}

	return provider, nil
}

const (
	// controlPlaneBootstrapInfix marks a machine config secret as control plane bootstrap data.
	controlPlaneBootstrapInfix = "-controlplane-"
	// bootstrapDataSuffix is the suffix of bootstrap data secrets.
	bootstrapDataSuffix = "-bootstrap-data"
)

// PickControlPlaneBootstrapData returns the machine config bytes of the
// cluster's control plane bootstrap data secret, picking the newest one when
// several exist. Returns nil when the given secrets carry none.
func PickControlPlaneBootstrapData(secrets []corev1.Secret, clusterName string) []byte {
	sort.Slice(secrets, func(i int, j int) bool {
		return secrets[i].CreationTimestamp.After(secrets[j].CreationTimestamp.Time)
	})

	for _, secret := range secrets {
		isControlPlaneBootstrapData := strings.Contains(secret.Name, clusterName+controlPlaneBootstrapInfix) &&
			strings.HasSuffix(secret.Name, bootstrapDataSuffix)
		if isControlPlaneBootstrapData {
			return secret.Data["value"]
		}
	}

	return nil
}

// oidcClientObjectName is the suffix of the Secret rendered by the
// kommodity-cluster chart (templates/talos/oidc-client-secret.yaml) carrying the
// kubelogin client flags (and possibly a client secret) for the cluster's UI
// kubeconfig. A Secret rather than a ConfigMap because the flags may carry
// sensitive material such as --oidc-client-secret.
const oidcClientObjectName = "-oidc-client"

// getOIDCClientExtraFlags reads the cluster's OIDC client Secret from the
// management cluster and returns the literal kubelogin flags it carries. Returns
// nil (no error) when the Secret is absent — client flags are optional.
func getOIDCClientExtraFlags(
	ctx context.Context,
	clusterName string,
	namespace string,
	kubeClient kubernetes.Interface,
) ([]string, error) {
	secret, err := kubeClient.CoreV1().Secrets(namespace).Get(
		ctx, clusterName+oidcClientObjectName, metav1.GetOptions{},
	)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("failed to get OIDC client secret %s/%s: %w",
			namespace, clusterName+oidcClientObjectName, err)
	}

	raw, ok := secret.Data["clientExtraFlags"]
	if !ok || len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}

	var flags []string

	err = json.Unmarshal(raw, &flags)
	if err != nil {
		return nil, fmt.Errorf("failed to parse clientExtraFlags from %s/%s: %w",
			namespace, secret.Name, err)
	}

	return flags, nil
}
