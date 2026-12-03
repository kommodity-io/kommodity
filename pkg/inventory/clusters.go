package inventory

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/ui/api"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// kubeconfigSecretSuffix is the suffix of the cluster kubeconfig secret in the Kommodity namespace.
	kubeconfigSecretSuffix = "-kubeconfig" //nolint:gosec // a secret name suffix, not a credential
	// secretValueKey is the data key holding the payload in Kommodity's generated secrets.
	secretValueKey = "value"
	// oidcClientIDArg is the apiserver extraArgs key holding the OIDC audience.
	oidcClientIDArg = "oidc-client-id"
	// controlPlaneBootstrapInfix marks a machine config secret as control plane bootstrap data.
	controlPlaneBootstrapInfix = "-controlplane-"
	// bootstrapDataSuffix is the suffix of bootstrap data secrets.
	bootstrapDataSuffix = "-bootstrap-data"
)

// ClusterInventoryItem holds the non-secret public API facts of a single cluster.
type ClusterInventoryItem struct {
	Name              string `json:"name"`
	APIServer         string `json:"apiServer"`
	CACertificate     string `json:"caCertificate"`
	OIDCAudience      string `json:"oidcAudience"`
	KubernetesVersion string `json:"kubernetesVersion"`
}

// ClusterInventoryResponse is the response of the cluster inventory endpoint.
type ClusterInventoryResponse struct {
	Clusters []ClusterInventoryItem `json:"clusters"`
}

// buildClusterInventory assembles the fleet inventory from the CAPI cluster
// list plus per-cluster facts. The endpoint is deliberately total: a cluster
// with a missing or unparsable kubeconfig secret, or without OIDC configured,
// is still listed with empty fields — a discovery consumer prefers every
// cluster with best-effort facts over a partial list. Extraction failures
// are logged, never surfaced as errors.
func buildClusterInventory(
	ctx context.Context,
	ctrlClient ctrlclient.Client,
	kubeClient kubernetes.Interface,
) (*ClusterInventoryResponse, error) {
	logger := logging.FromContext(ctx)

	clusterInfos, err := api.GetClusterList(ctx, ctrlClient, kubeClient)
	if err != nil {
		return nil, fmt.Errorf("failed to list clusters: %w", err)
	}

	items := make([]ClusterInventoryItem, 0, len(clusterInfos))

	for _, info := range clusterInfos {
		item := ClusterInventoryItem{
			Name:              info.Name,
			KubernetesVersion: info.KubernetesVersion,
		}

		apiServer, caCertificate, kubeConfigErr := getKubeconfigFacts(ctx, info.Name, kubeClient)
		if kubeConfigErr != nil {
			logger.Warn("failed to extract kubeconfig facts",
				zap.String("cluster", info.Name),
				zap.Error(kubeConfigErr),
			)
		} else {
			item.APIServer = apiServer
			item.CACertificate = caCertificate
		}

		oidcAudience, oidcErr := getOIDCAudience(ctx, info.Name, kubeClient)
		if oidcErr != nil {
			logger.Warn("failed to extract OIDC audience",
				zap.String("cluster", info.Name),
				zap.Error(oidcErr),
			)
		} else {
			item.OIDCAudience = oidcAudience
		}

		items = append(items, item)
	}

	sort.Slice(items, func(i int, j int) bool {
		return items[i].Name < items[j].Name
	})

	return &ClusterInventoryResponse{Clusters: items}, nil
}

// getKubeconfigFacts extracts the apiserver URL and PEM-encoded CA certificate
// from the cluster's admin kubeconfig secret — and nothing else: the kubeconfig
// credentials are never exposed.
func getKubeconfigFacts(
	ctx context.Context,
	clusterName string,
	kubeClient kubernetes.Interface,
) (string, string, error) {
	secret, err := kubeClient.CoreV1().Secrets(config.KommodityNamespace).Get(
		ctx, clusterName+kubeconfigSecretSuffix, metav1.GetOptions{},
	)
	if err != nil {
		return "", "", fmt.Errorf("failed to get kubeconfig secret: %w", err)
	}

	kubeConfigBytes, hasValue := secret.Data[secretValueKey]
	if !hasValue || kubeConfigBytes == nil {
		return "", "", fmt.Errorf("%w: %s", ErrKubeConfigSecretIsEmpty, clusterName+kubeconfigSecretSuffix)
	}

	kubeConfig, err := clientcmd.Load(kubeConfigBytes)
	if err != nil {
		return "", "", fmt.Errorf("failed to load kubeconfig: %w", err)
	}

	currentContext, hasContext := kubeConfig.Contexts[kubeConfig.CurrentContext]
	if !hasContext || currentContext == nil {
		return "", "", fmt.Errorf("%w: %s", ErrNoCurrentContext, clusterName)
	}

	cluster, hasCluster := kubeConfig.Clusters[currentContext.Cluster]
	if !hasCluster || cluster == nil {
		return "", "", fmt.Errorf("%w: %s", ErrNoClusterInKubeConfig, clusterName)
	}

	// clientcmd.Load already base64-decodes certificate-authority-data, so
	// the raw bytes are the PEM-encoded certificate.
	return cluster.Server, string(cluster.CertificateAuthorityData), nil
}

// getOIDCAudience returns the OIDC audience (the oidc-client-id apiserver
// extraArg) from the cluster's machine config. A cluster without OIDC
// configured yields an empty audience, not an error.
func getOIDCAudience(
	ctx context.Context,
	clusterName string,
	kubeClient kubernetes.Interface,
) (string, error) {
	provider, err := getFirstMachineConfig(ctx, clusterName, kubeClient)
	if err != nil {
		return "", fmt.Errorf("failed to get machine config: %w", err)
	}

	if provider.Cluster() == nil || provider.Cluster().APIServer() == nil {
		return "", nil
	}

	extraArgs := provider.Cluster().APIServer().ExtraArgs()
	if extraArgs == nil {
		return "", nil
	}

	if clientID, hasClientID := firstExtraArg(extraArgs, oidcClientIDArg); hasClientID {
		return clientID, nil
	}

	return "", nil
}

func firstExtraArg(extraArgs map[string][]string, key string) (string, bool) {
	values, ok := extraArgs[key]
	if !ok || len(values) == 0 || values[0] == "" {
		return "", false
	}

	return values[0], true
}

// getFirstMachineConfig reads the cluster's control plane bootstrap data
// secret and parses it with the talos configloader.
func getFirstMachineConfig(
	ctx context.Context,
	clusterName string,
	kubeClient kubernetes.Interface,
) (talosconfig.Provider, error) {
	machineConfigList, err := kubeClient.CoreV1().Secrets(api.DefaultNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: api.ClusterNameLabel + "=" + clusterName,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list machine config secrets: %w", err)
	}

	if len(machineConfigList.Items) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoMachineConfigSecret, clusterName)
	}

	sort.Slice(machineConfigList.Items, func(i int, j int) bool {
		return machineConfigList.Items[i].CreationTimestamp.After(machineConfigList.Items[j].CreationTimestamp.Time)
	})

	var machineConfigData []byte

	for _, secret := range machineConfigList.Items {
		isControlPlaneBootstrapData := strings.Contains(secret.Name, clusterName+controlPlaneBootstrapInfix) &&
			strings.HasSuffix(secret.Name, bootstrapDataSuffix)
		if isControlPlaneBootstrapData {
			machineConfigData = secret.Data[secretValueKey]

			break
		}
	}

	if machineConfigData == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoControlPlaneBootstrapData, clusterName)
	}

	provider, err := configloader.NewFromBytes(machineConfigData)
	if err != nil {
		return nil, fmt.Errorf("failed to load machine config: %w", err)
	}

	return provider, nil
}
