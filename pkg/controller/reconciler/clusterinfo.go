package reconciler

import (
	"context"
	"fmt"
	"strings"

	kommodityv1alpha1 "github.com/kommodity-io/kommodity/apis/v1alpha1"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/ui/api"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	taloscontrolplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/go-logr/zapr"
)

const (
	kubeconfigSecretSuffix        = "-kubeconfig" //nolint:gosec // a name suffix, not a credential
	secretValueKey                = "value"
	oidcClientIDArg               = "oidc-client-id"
	clusterInfoManagedByLabel     = "kommodity.io/managed-by"
	clusterInfoManagedByValue     = "cluster-info"
	kubeconfigSecretMissingReason = "KubeconfigSecretMissing"
	clusterKind                   = "Cluster"
	factsReadyType                = "FactsReady"
	factsReadyReason              = "FactsReady"
)

// ClusterInfoReconciler mirrors one CAPI Cluster's non-secret public API facts
// into a ClusterInfo. Only the server URL and CA ever leave the kubeconfig
// secret — credentials are never carried.
type ClusterInfoReconciler struct {
	client.Client
}

// SetupWithManager registers the reconciler with the controller manager.
func (r *ClusterInfoReconciler) SetupWithManager(
	ctx context.Context,
	mgr ctrl.Manager,
	opt controller.Options,
) error {
	logging.FromContext(ctx).Info("Setting up cluster info reconciler")

	builder := ctrl.NewControllerManagedBy(mgr).
		Named("kommodity-cluster-info").
		For(&clusterv1.Cluster{}).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.clustersForFactsSecret),
		).
		Watches(
			&taloscontrolplanev1.TalosControlPlane{},
			handler.EnqueueRequestsFromMapFunc(r.clustersForControlPlane),
		).
		WithOptions(opt).
		WithEventFilter(predicates.ResourceNotPaused(
			mgr.GetScheme(),
			zapr.NewLogger(logging.FromContext(ctx)),
		))

	err := builder.Complete(r)
	if err != nil {
		return fmt.Errorf("failed setting up cluster info reconciler with manager: %w", err)
	}

	return nil
}

// Reconcile observes one Cluster's public API facts and upserts its ClusterInfo.
func (r *ClusterInfoReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logging.FromContext(ctx)

	cluster := &clusterv1.Cluster{}

	err := r.Get(ctx, req.NamespacedName, cluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// The ownerReference hands deletion to the garbage collector.
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("failed to get Cluster %s: %w", req.String(), err)
	}

	facts, requeue := r.observeFacts(ctx, cluster)

	// The ClusterInfo exists as soon as the Cluster does — with empty facts
	// while the kubeconfig secret is missing — so the inventory stays total.
	err = r.upsertClusterInfo(ctx, cluster, facts)
	if err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("Reconciled ClusterInfo", zap.String("cluster", req.String()))

	if requeue {
		return ctrl.Result{RequeueAfter: RequeueAfter}, nil
	}

	return ctrl.Result{}, nil
}

// clustersForFactsSecret maps kubeconfig and bootstrap secrets to their Cluster.
func (r *ClusterInfoReconciler) clustersForFactsSecret(
	_ context.Context,
	object client.Object,
) []ctrl.Request {
	secret, ok := object.(*corev1.Secret)
	if !ok {
		return nil
	}

	requests := make([]ctrl.Request, 0, 1)

	if clusterName, isKubeconfig := strings.CutSuffix(secret.Name, kubeconfigSecretSuffix); isKubeconfig {
		kubeconfigKey := client.ObjectKey{Namespace: secret.Namespace, Name: clusterName}
		requests = append(requests, ctrl.Request{NamespacedName: kubeconfigKey})
	}

	if clusterName, labeled := secret.Labels[api.ClusterNameLabel]; labeled {
		machineConfigKey := client.ObjectKey{Namespace: secret.Namespace, Name: clusterName}
		requests = append(requests, ctrl.Request{NamespacedName: machineConfigKey})
	}

	return requests
}

// clustersForControlPlane maps a TalosControlPlane to its Cluster.
func (r *ClusterInfoReconciler) clustersForControlPlane(
	_ context.Context,
	object client.Object,
) []ctrl.Request {
	controlPlane, ok := object.(*taloscontrolplanev1.TalosControlPlane)
	if !ok {
		return nil
	}

	clusterName, labeled := controlPlane.Labels[api.ClusterNameLabel]
	if !labeled {
		return nil
	}

	controlPlaneKey := client.ObjectKey{Namespace: controlPlane.Namespace, Name: clusterName}

	return []ctrl.Request{{NamespacedName: controlPlaneKey}}
}

// clusterInfoFacts carries one cluster's observed public API facts.
type clusterInfoFacts struct {
	apiServer         string
	caCertificate    string
	oidcAudience      string
	kubernetesVersion string
}

// observeFacts gathers the facts best-effort: whatever is known is returned
// immediately, unknown facts stay empty, and only a not-yet-created kubeconfig
// secret requeues — the facts already observable without it (audience,
// version) land on the ClusterInfo the moment the Cluster exists.
func (r *ClusterInfoReconciler) observeFacts(
	ctx context.Context,
	cluster *clusterv1.Cluster,
) (clusterInfoFacts, bool) {
	logger := logging.FromContext(ctx)

	facts := clusterInfoFacts{}
	requeue := false

	kubeconfigSecret := &corev1.Secret{}

	err := r.Get(ctx, client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:     cluster.Name + kubeconfigSecretSuffix,
	}, kubeconfigSecret)
	switch {
	case apierrors.IsNotFound(err):
		requeue = true
	case err != nil:
		logger.Warn("failed to get kubeconfig secret",
			zap.String("cluster", cluster.Namespace+"/"+cluster.Name),
			zap.Error(err))
	default:
		kubeconfigFacts, parseErr := parseKubeconfigFacts(kubeconfigSecret.Data[secretValueKey])
		if parseErr != nil {
			logger.Warn("failed to extract kubeconfig facts",
				zap.String("cluster", cluster.Namespace+"/"+cluster.Name),
				zap.Error(parseErr))
		} else {
			facts.apiServer = kubeconfigFacts.apiServer
			facts.caCertificate = kubeconfigFacts.caCertificate
		}
	}

	audience, audienceErr := r.observeOIDCAudience(ctx, cluster)
	if audienceErr != nil {
		logger.Warn("failed to extract OIDC audience",
			zap.String("cluster", cluster.Namespace+"/"+cluster.Name),
			zap.Error(audienceErr))
	} else {
		facts.oidcAudience = audience
	}

	facts.kubernetesVersion = r.observeKubernetesVersion(ctx, cluster)

	return facts, requeue
}

// observeOIDCAudience extracts the OIDC audience from the machine config.
func (r *ClusterInfoReconciler) observeOIDCAudience(
	ctx context.Context,
	cluster *clusterv1.Cluster,
) (string, error) {
	secretList := &corev1.SecretList{}

	err := r.List(ctx, secretList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels{api.ClusterNameLabel: cluster.Name},
	)
	if err != nil {
		return "", fmt.Errorf("failed to list machine config secrets: %w", err)
	}

	machineConfigData := api.PickControlPlaneBootstrapData(secretList.Items, cluster.Name)
	if machineConfigData == nil {
		return "", nil
	}

	audience, err := oidcAudienceFromMachineConfig(machineConfigData)
	if err != nil {
		return "", fmt.Errorf("failed to load machine config: %w", err)
	}

	return audience, nil
}

// observeKubernetesVersion reads the version from the TalosControlPlane.
func (r *ClusterInfoReconciler) observeKubernetesVersion(
	ctx context.Context,
	cluster *clusterv1.Cluster,
) string {
	controlPlaneList := &taloscontrolplanev1.TalosControlPlaneList{}

	err := r.List(ctx, controlPlaneList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels{api.ClusterNameLabel: cluster.Name},
	)
	if err != nil {
		logging.FromContext(ctx).Warn("failed to list control planes",
			zap.String("cluster", cluster.Namespace+"/"+cluster.Name),
			zap.Error(err))

		return ""
	}

	for i := range controlPlaneList.Items {
		controlPlane := &controlPlaneList.Items[i]

		if controlPlane.Spec.Version == "" {
			continue
		}

		return controlPlane.Spec.Version
	}

	return ""
}

// upsertClusterInfo upserts the Cluster's ClusterInfo and its status.
func (r *ClusterInfoReconciler) upsertClusterInfo(
	ctx context.Context,
	cluster *clusterv1.Cluster,
	facts clusterInfoFacts,
) error {
	clusterInfoMeta := metav1.ObjectMeta{
		Name:      cluster.Name,
		Namespace: cluster.Namespace,
	}

	clusterInfo := &kommodityv1alpha1.ClusterInfo{
		ObjectMeta: clusterInfoMeta,
	}

	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, clusterInfo, func() error {
		if clusterInfo.Labels == nil {
			clusterInfo.Labels = map[string]string{}
		}

		clusterInfo.Labels[clusterInfoManagedByLabel] = clusterInfoManagedByValue
		clusterInfo.Labels[api.ClusterNameLabel] = cluster.Name
		clusterInfo.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       clusterKind,
			Name:       cluster.Name,
			UID:        cluster.UID,
		}}

		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to upsert ClusterInfo %s: %w", cluster.Namespace+"/"+cluster.Name, err)
	}

	clusterInfo.Status = observedStatus(cluster, facts)

	err = r.Status().Update(ctx, clusterInfo)
	if err != nil {
		return fmt.Errorf("failed to update ClusterInfo status %s: %w", cluster.Namespace+"/"+cluster.Name, err)
	}

	return nil
}

// observedStatus builds the status from the observed facts.
func observedStatus(cluster *clusterv1.Cluster, facts clusterInfoFacts) kommodityv1alpha1.ClusterInfoStatus {
	condition := metav1.Condition{
		Type:               factsReadyType,
		Status:             metav1.ConditionTrue,
		Reason:             factsReadyReason,
		Message:            "cluster API facts observed",
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: cluster.Generation,
	}

	if facts.apiServer == "" {
		condition.Status = metav1.ConditionFalse
		condition.Reason = kubeconfigSecretMissingReason
		condition.Message = "kubeconfig facts are missing or unparsable"
	}

	return kommodityv1alpha1.ClusterInfoStatus{
		APIServer:         facts.apiServer,
		CACertificate:      facts.caCertificate,
		OIDCAudience:       facts.oidcAudience,
		KubernetesVersion:  facts.kubernetesVersion,
		ObservedGeneration: cluster.Generation,
		Conditions:         []metav1.Condition{condition},
	}
}

// kubeconfigFacts is the non-secret subset of a kubeconfig.
type kubeconfigFacts struct {
	apiServer     string
	caCertificate string
}

// parseKubeconfigFacts extracts the non-secret facts; credentials never leave.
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

	kubeconfigCluster, hasCluster := kubeConfig.Clusters[currentContext.Cluster]
	if !hasCluster || kubeconfigCluster == nil {
		return kubeconfigFacts{}, fmt.Errorf("%w", ErrNoClusterInKubeConfig)
	}

	// clientcmd.Load already base64-decodes certificate-authority-data.
	return kubeconfigFacts{
		apiServer:     kubeconfigCluster.Server,
		caCertificate: string(kubeconfigCluster.CertificateAuthorityData),
	}, nil
}

// oidcAudienceFromMachineConfig extracts the oidc-client-id extraArg.
func oidcAudienceFromMachineConfig(machineConfigData []byte) (string, error) {
	provider, err := configloader.NewFromBytes(machineConfigData)
	if err != nil {
		return "", fmt.Errorf("failed to load machine config: %w", err)
	}

	// machinery v1.14 moved the apiserver config from ClusterConfig
	// to the K8sAPIServerConfig k8s bridge.
	extraArgs := provider.K8sAPIServerConfig().ExtraArgs()
	if len(extraArgs) == 0 {
		return "", nil
	}

	if clientID, hasClientID := api.FirstExtraArg(extraArgs, oidcClientIDArg); hasClientID {
		return clientID, nil
	}

	return "", nil
}
