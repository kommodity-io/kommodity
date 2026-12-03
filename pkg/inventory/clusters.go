package inventory

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/ui/api"
	taloscontrolplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// kubeconfigSecretSuffix is the suffix of the cluster kubeconfig secret in the Kommodity namespace.
	kubeconfigSecretSuffix = "-kubeconfig" //nolint:gosec // a secret name suffix, not a credential
	// secretValueKey is the data key holding the payload in Kommodity's generated secrets.
	secretValueKey = "value"
	// oidcClientIDArg is the apiserver extraArgs key holding the OIDC audience.
	oidcClientIDArg = "oidc-client-id"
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

type kubeconfigFacts struct {
	apiServer     string
	caCertificate string
}

// buildClusterInventory assembles the fleet inventory from the CAPI cluster
// list plus per-cluster facts. The endpoint is deliberately total: a cluster
// with a missing or unparsable kubeconfig secret, or without OIDC configured,
// is still listed with empty fields — a discovery consumer prefers every
// cluster with best-effort facts over a partial list. Facts come from four
// batched reads (clusters, control planes, and one secret list per
// namespace), independent of fleet size; fact extraction failures are logged,
// never surfaced as errors. Only the cluster listing itself is fatal.
func buildClusterInventory(
	ctx context.Context,
	ctrlClient ctrlclient.Client,
	kubeClient kubernetes.Interface,
) (*ClusterInventoryResponse, error) {
	logger := logging.FromContext(ctx)

	clusters, err := listClusters(ctx, ctrlClient)
	if err != nil {
		return nil, err
	}

	kubernetesVersions, err := fetchKubernetesVersions(ctx, ctrlClient)
	if err != nil {
		logger.Warn("failed to fetch kubernetes versions", zap.Error(err))
	}

	kubeconfigFactsMap, err := fetchKubeconfigFacts(ctx, kubeClient)
	if err != nil {
		logger.Warn("failed to fetch kubeconfig facts", zap.Error(err))
	}

	oidcAudiences, err := fetchOIDCAudiences(ctx, kubeClient)
	if err != nil {
		logger.Warn("failed to fetch OIDC audiences", zap.Error(err))
	}

	items := make([]ClusterInventoryItem, 0, len(clusters))

	for _, cluster := range clusters {
		facts := kubeconfigFactsMap[cluster.Name]

		items = append(items, ClusterInventoryItem{
			Name:              cluster.Name,
			APIServer:         facts.apiServer,
			CACertificate:     facts.caCertificate,
			OIDCAudience:      oidcAudiences[cluster.Name],
			KubernetesVersion: kubernetesVersions[cluster.Name],
		})
	}

	sort.Slice(items, func(i int, j int) bool {
		return items[i].Name < items[j].Name
	})

	return &ClusterInventoryResponse{Clusters: items}, nil
}

func listClusters(ctx context.Context, ctrlClient ctrlclient.Client) ([]clusterv1.Cluster, error) {
	var clusterList clusterv1.ClusterList

	err := ctrlClient.List(ctx, &clusterList)
	if err != nil {
		return nil, fmt.Errorf("failed to list clusters: %w", err)
	}

	return clusterList.Items, nil
}

func fetchKubernetesVersions(
	ctx context.Context,
	ctrlClient ctrlclient.Client,
) (map[string]string, error) {
	var controlPlaneList taloscontrolplanev1.TalosControlPlaneList

	err := ctrlClient.List(ctx, &controlPlaneList)
	if err != nil {
		return nil, fmt.Errorf("failed to list control planes: %w", err)
	}

	versions := make(map[string]string, len(controlPlaneList.Items))

	for _, controlPlane := range controlPlaneList.Items {
		clusterName, ok := controlPlane.Labels[api.ClusterNameLabel]
		if !ok || controlPlane.Spec.Version == "" {
			continue
		}

		versions[clusterName] = controlPlane.Spec.Version
	}

	return versions, nil
}

// fetchKubeconfigFacts reads every kubeconfig secret in the Kommodity
// namespace in one call and extracts the non-secret facts of each — the
// apiserver URL and PEM-encoded CA certificate, and nothing else: the
// kubeconfig credentials are never exposed. Unparsable secrets are skipped.
func fetchKubeconfigFacts(
	ctx context.Context,
	kubeClient kubernetes.Interface,
) (map[string]kubeconfigFacts, error) {
	logger := logging.FromContext(ctx)

	secretList, err := kubeClient.CoreV1().Secrets(config.KommodityNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list kubeconfig secrets: %w", err)
	}

	facts := make(map[string]kubeconfigFacts)

	for i := range secretList.Items {
		secret := &secretList.Items[i]

		clusterName, isKubeconfigSecret := strings.CutSuffix(secret.Name, kubeconfigSecretSuffix)
		if !isKubeconfigSecret {
			continue
		}

		item, parseErr := parseKubeconfigFacts(secret.Data[secretValueKey])
		if parseErr != nil {
			logger.Warn("failed to extract kubeconfig facts",
				zap.String("cluster", clusterName),
				zap.Error(parseErr),
			)

			continue
		}

		facts[clusterName] = item
	}

	return facts, nil
}

func parseKubeconfigFacts(kubeconfigBytes []byte) (kubeconfigFacts, error) {
	if len(kubeconfigBytes) == 0 {
		return kubeconfigFacts{}, fmt.Errorf("%w", api.ErrKubeConfigSecretIsEmpty)
	}

	kubeConfig, err := clientcmd.Load(kubeconfigBytes)
	if err != nil {
		return kubeconfigFacts{}, fmt.Errorf("failed to load kubeconfig: %w", err)
	}

	currentContext, hasContext := kubeConfig.Contexts[kubeConfig.CurrentContext]
	if !hasContext || currentContext == nil {
		return kubeconfigFacts{}, fmt.Errorf("%w", ErrNoCurrentContext)
	}

	cluster, hasCluster := kubeConfig.Clusters[currentContext.Cluster]
	if !hasCluster || cluster == nil {
		return kubeconfigFacts{}, fmt.Errorf("%w", ErrNoClusterInKubeConfig)
	}

	// clientcmd.Load already base64-decodes certificate-authority-data, so
	// the raw bytes are the PEM-encoded certificate.
	return kubeconfigFacts{
		apiServer:     cluster.Server,
		caCertificate: string(cluster.CertificateAuthorityData),
	}, nil
}

// fetchOIDCAudiences reads every machine config secret in one call and
// extracts each cluster's OIDC audience (the oidc-client-id apiserver
// extraArg). Clusters without OIDC configured yield an empty audience;
// clusters with no machine config are simply absent from the map.
func fetchOIDCAudiences(
	ctx context.Context,
	kubeClient kubernetes.Interface,
) (map[string]string, error) {
	logger := logging.FromContext(ctx)

	secretList, err := kubeClient.CoreV1().Secrets(api.DefaultNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: api.ClusterNameLabel,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list machine config secrets: %w", err)
	}

	bootstrapData := make(map[string][]byte)

	for i := range secretList.Items {
		secret := &secretList.Items[i]

		clusterName, ok := secret.Labels[api.ClusterNameLabel]
		if !ok {
			continue
		}

		if _, exists := bootstrapData[clusterName]; exists {
			continue
		}

		machineConfigData := api.PickControlPlaneBootstrapData(secretList.Items, clusterName)
		if machineConfigData == nil {
			continue
		}

		bootstrapData[clusterName] = machineConfigData
	}

	audiences := make(map[string]string, len(bootstrapData))

	for clusterName, machineConfigData := range bootstrapData {
		audience, audienceErr := oidcAudienceFromMachineConfig(machineConfigData)
		if audienceErr != nil {
			logger.Warn("failed to extract OIDC audience",
				zap.String("cluster", clusterName),
				zap.Error(audienceErr),
			)

			continue
		}

		audiences[clusterName] = audience
	}

	return audiences, nil
}

func oidcAudienceFromMachineConfig(machineConfigData []byte) (string, error) {
	provider, err := configloader.NewFromBytes(machineConfigData)
	if err != nil {
		return "", fmt.Errorf("failed to load machine config: %w", err)
	}

	if provider.Cluster() == nil || provider.Cluster().APIServer() == nil {
		return "", nil
	}

	extraArgs := provider.Cluster().APIServer().ExtraArgs()
	if extraArgs == nil {
		return "", nil
	}

	if clientID, hasClientID := api.FirstExtraArg(extraArgs, oidcClientIDArg); hasClientID {
		return clientID, nil
	}

	return "", nil
}
