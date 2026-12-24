// Package server provides in the implementation of the Kubernetes API Server
package server

import (
	"context"
	"fmt"

	kommodityv1alpha1 "github.com/kommodity-io/kommodity/apis/v1alpha1"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/kine"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/provider"
	"github.com/kommodity-io/kommodity/pkg/storage/configmaps"
	"github.com/kommodity-io/kommodity/pkg/storage/endpoints"
	"github.com/kommodity-io/kommodity/pkg/storage/events"
	"github.com/kommodity-io/kommodity/pkg/storage/leases"
	"github.com/kommodity-io/kommodity/pkg/storage/namespaces"
	"github.com/kommodity-io/kommodity/pkg/storage/rbac"
	"github.com/kommodity-io/kommodity/pkg/storage/secrets"
	"github.com/kommodity-io/kommodity/pkg/storage/serviceaccount"
	"github.com/kommodity-io/kommodity/pkg/storage/services"
	"github.com/kommodity-io/kommodity/pkg/storage/storage"
	"github.com/kommodity-io/kommodity/pkg/storage/webhookconfigurations"
	"go.uber.org/zap"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationapiv1 "k8s.io/api/authorization/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	auth "k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	aggregatorapiserver "k8s.io/kube-aggregator/pkg/apiserver"

	// Used to register the API schemes to force init() to be called.
	_ "k8s.io/kube-aggregator/pkg/client/clientset_generated/clientset/scheme"
)

const (
	defaultResyncPeriod = 10 // in minutes
)

// New creates a new Kubernetes API Server.
//
//nolint:cyclop, funlen // Too long or too complex due to many error checks and setup steps, no real complexity here
func New(ctx context.Context, cfg *config.KommodityConfig) (*aggregatorapiserver.APIAggregator, error) {
	logger := logging.FromContext(ctx)

	scheme := runtime.NewScheme()

	err := enhanceScheme(scheme)
	if err != nil {
		return nil, fmt.Errorf("failed to enhance local scheme: %w", err)
	}

	mapInternalAliases(scheme)

	providerCache, err := provider.NewProviderCache(scheme)
	if err != nil {
		return nil, fmt.Errorf("failed to create provider cache: %w", err)
	}

	err = providerCache.LoadCache(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to load provider cache: %w", err)
	}

	codecs := serializer.NewCodecFactory(scheme)

	genericServerConfig, signingKey, err := setupAPIServerConfig(ctx, cfg, scheme, codecs)
	if err != nil {
		return nil, fmt.Errorf("failed to setup config for the generic api server: %w", err)
	}

	crdServer, err := newAPIExtensionServer(cfg, genericServerConfig, codecs, genericapiserver.NewEmptyDelegate())
	if err != nil {
		return nil, fmt.Errorf("failed to create apiextensions (CRD) server: %w", err)
	}

	// Creates a new API Server with self-signed certs settings
	genericServer, err := genericServerConfig.Complete().New("kommodity-api-server", crdServer.GenericAPIServer)
	if err != nil {
		return nil, fmt.Errorf("failed to build the generic api server: %w", err)
	}

	logger.Info("Setting up legacy API")

	legacyAPI, err := setupLegacyAPI(cfg, scheme, codecs, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to setup legacy API group info for the generic API server: %w", err)
	}

	logger.Info("Installing legacy API group")

	err = genericServer.InstallLegacyAPIGroup("/api", legacyAPI)
	if err != nil {
		return nil, fmt.Errorf("failed to install legacy API group into the generic API server: %w", err)
	}

	logger.Info("Installing authorization API group")

	authorizationAPI := setupAuthorizationAPIGroupInfo(
		cfg, scheme, codecs, genericServerConfig.Authorization.Authorizer)

	err = genericServer.InstallAPIGroup(authorizationAPI)
	if err != nil {
		return nil, fmt.Errorf("failed to install authorization API group into the generic API server: %w", err)
	}

	logger.Info("Installing rbac API group")

	rbacAPI, err := setupRBACAPIGroupInfo(cfg, scheme, codecs)
	if err != nil {
		return nil, fmt.Errorf("failed to setup rbac API group info: %w", err)
	}

	err = genericServer.InstallAPIGroup(rbacAPI)
	if err != nil {
		return nil, fmt.Errorf("failed to install rbac API group into the generic API server: %w", err)
	}

	storageAPI, err := setupStorageAPIGroupInfo(cfg, scheme, codecs)
	if err != nil {
		return nil, fmt.Errorf("failed to setup storage API group info: %w", err)
	}

	err = genericServer.InstallAPIGroup(storageAPI)
	if err != nil {
		return nil, fmt.Errorf("failed to install storage API group into the generic API server: %w", err)
	}

	admissionRegistrationAPI, err := setupAdmissionRegistrationAPIGroupInfo(cfg, scheme, codecs)
	if err != nil {
		return nil, fmt.Errorf("failed to setup admissionregistration API group info: %w", err)
	}

	err = genericServer.InstallAPIGroup(admissionRegistrationAPI)
	if err != nil {
		return nil, fmt.Errorf("failed to install admissionregistration API group into the generic API server: %w", err)
	}

	coordinationAPI, err := setupCoordinationAPIGroupInfo(cfg, scheme, codecs)
	if err != nil {
		return nil, fmt.Errorf("failed to setup coordination API group info: %w", err)
	}

	err = genericServer.InstallAPIGroup(coordinationAPI)
	if err != nil {
		return nil, fmt.Errorf("failed to install coordination API group into the generic API server: %w", err)
	}

	logger.Info("Creating new API aggregator server")

	controllerScheme := runtime.NewScheme()

	err = enhanceScheme(controllerScheme)
	if err != nil {
		return nil, fmt.Errorf("failed to enhance controller scheme: %w", err)
	}

	err = provider.AddAllProvidersToScheme(controllerScheme)
	if err != nil {
		return nil, fmt.Errorf("failed to add providers to controller scheme: %w", err)
	}

	// The ClusterInfo reconciler needs the k8s.kommodity.io types in the
	// controller scheme; the API server needs nothing — apiextensions serves
	// custom resources generically from the CRD registration.
	err = kommodityv1alpha1.AddToScheme(controllerScheme)
	if err != nil {
		return nil, fmt.Errorf("failed to add kommodity api to controller scheme: %w", err)
	}

	//nolint:contextcheck // No need to pass context here as its not used in the function call
	aggregatorServer, err := newAPIAggregatorServer(
		cfg,
		genericServerConfig,
		providerCache,
		controllerScheme,
		codecs,
		genericServer,
		crdServer.Informers.Apiextensions().V1().CustomResourceDefinitions(),
		signingKey,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to setup API aggregator server: %w", err)
	}

	return aggregatorServer, nil
}

//nolint:funlen // Too long or too complex due to many error checks and setup steps, no real complexity here
func setupLegacyAPI(
	cfg *config.KommodityConfig,
	scheme *runtime.Scheme,
	codecs serializer.CodecFactory,
	logger *zap.Logger,
) (*genericapiserver.APIGroupInfo, error) {
	logger.Info("Creating Kine legacy storage config")

	noConv := serializer.WithoutConversionCodecFactory{CodecFactory: codecs}

	kineStorageConfig, err := kine.NewKineStorageConfig(cfg, noConv.LegacyCodec(corev1.SchemeGroupVersion))
	if err != nil {
		return nil, fmt.Errorf("unable to create Kine legacy storage config: %w", err)
	}

	coreAPIGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(corev1.GroupName, scheme,
		runtime.NewParameterCodec(scheme), codecs)

	logger.Info("Creating REST storage service for core v1 endpoints")

	endpointsStorage, err := endpoints.NewEndpointsREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for core v1 endpoints: %w", err)
	}

	logger.Info("Creating REST storage service for core v1 namespaces")

	namespacesStorage, err := namespaces.NewNamespacesREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for core v1 namespaces: %w", err)
	}

	logger.Info("Creating REST storage service for core v1 secrets")

	secretsStorage, err := secrets.NewSecretsREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for core v1 secrets: %w", err)
	}

	logger.Info("Creating REST storage service for core v1 services")

	servicesStorage, err := services.NewServicesREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for core v1 services: %w", err)
	}

	logger.Info("Creating REST storage service for core v1 configmaps")

	configmapsStorage, err := configmaps.NewConfigMapsREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for core v1 configmaps: %w", err)
	}

	logger.Info("Creating REST storage service for core v1 events")

	eventsStorage, err := events.NewEventsREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for core v1 events: %w", err)
	}

	logger.Info("Creating REST storage service for core v1 serviceaccounts")

	serviceAccountStorage, err := serviceaccount.NewServiceAccountREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for core v1 serviceaccounts: %w", err)
	}

	coreAPIGroupInfo.VersionedResourcesStorageMap["v1"] = map[string]rest.Storage{
		"endpoints":       endpointsStorage,
		"namespaces":      namespacesStorage,
		"services":        servicesStorage,
		"secrets":         secretsStorage,
		"configmaps":      configmapsStorage,
		"events":          eventsStorage,
		"serviceaccounts": serviceAccountStorage,
	}

	return &coreAPIGroupInfo, nil
}

func setupAuthorizationAPIGroupInfo(_ *config.KommodityConfig,
	scheme *runtime.Scheme,
	codecs serializer.CodecFactory,
	authorizer auth.Authorizer) *genericapiserver.APIGroupInfo {
	apiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(
		authorizationapiv1.GroupName,
		scheme,
		runtime.NewParameterCodec(scheme),
		codecs,
	)

	apiGroupInfo.VersionedResourcesStorageMap["v1"] = map[string]rest.Storage{
		"selfsubjectaccessreviews": NewSelfSubjectAccessReviewREST(authorizer),
	}

	return &apiGroupInfo
}

func setupRBACAPIGroupInfo(cfg *config.KommodityConfig,
	scheme *runtime.Scheme,
	codecs serializer.CodecFactory) (*genericapiserver.APIGroupInfo, error) {
	apiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(
		rbacv1.GroupName,
		scheme,
		runtime.NewParameterCodec(scheme),
		codecs,
	)
	noConv := serializer.WithoutConversionCodecFactory{CodecFactory: codecs}

	kineStorageConfig, err := kine.NewKineStorageConfig(cfg, noConv.LegacyCodec(rbacv1.SchemeGroupVersion))
	if err != nil {
		return nil, fmt.Errorf("unable to create Kine legacy storage config: %w", err)
	}

	rolesStorage, err := rbac.NewRoleREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for rbac v1 roles: %w", err)
	}

	roleBindingsStorage, err := rbac.NewRoleBindingREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for rbac v1 rolebindings: %w", err)
	}

	clusterRolesStorage, err := rbac.NewClusterRoleREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for rbac v1 clusterroles: %w", err)
	}

	clusterRoleBindingsStorage, err := rbac.NewClusterRoleBindingREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for rbac v1 clusterrolebindings: %w", err)
	}

	apiGroupInfo.VersionedResourcesStorageMap["v1"] = map[string]rest.Storage{
		"roles":               rolesStorage,
		"rolebindings":        roleBindingsStorage,
		"clusterroles":        clusterRolesStorage,
		"clusterrolebindings": clusterRoleBindingsStorage,
	}

	return &apiGroupInfo, nil
}

func setupAdmissionRegistrationAPIGroupInfo(cfg *config.KommodityConfig,
	scheme *runtime.Scheme,
	codecs serializer.CodecFactory) (*genericapiserver.APIGroupInfo, error) {
	noConv := serializer.WithoutConversionCodecFactory{CodecFactory: codecs}

	kineStorageConfig, err := kine.NewKineStorageConfig(cfg,
		noConv.LegacyCodec(admissionregistrationv1.SchemeGroupVersion))
	if err != nil {
		return nil, fmt.Errorf("unable to create Kine legacy storage config: %w", err)
	}

	apiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(
		admissionregistrationv1.GroupName,
		scheme,
		runtime.NewParameterCodec(scheme),
		codecs,
	)
	apiGroupInfo.PrioritizedVersions = []schema.GroupVersion{admissionregistrationv1.SchemeGroupVersion}

	mutatingWebhookConfigStorage, err := webhookconfigurations.NewMutatingWebhookConfigurationREST(
		*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create mutating webhook configuration REST storage: %w", err)
	}

	validatingWebhookConfigStorage, err := webhookconfigurations.NewValidatingWebhookConfigurationREST(
		*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create validating webhook configuration REST storage: %w", err)
	}

	apiGroupInfo.VersionedResourcesStorageMap["v1"] = map[string]rest.Storage{
		"mutatingwebhookconfigurations":   mutatingWebhookConfigStorage,
		"validatingwebhookconfigurations": validatingWebhookConfigStorage,
	}

	return &apiGroupInfo, nil
}

// setupCoordinationAPIGroupInfo serves the leases by which the replicas of kommodity elect a leader.
func setupCoordinationAPIGroupInfo(cfg *config.KommodityConfig,
	scheme *runtime.Scheme,
	codecs serializer.CodecFactory) (*genericapiserver.APIGroupInfo, error) {
	apiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(
		coordinationv1.GroupName,
		scheme,
		runtime.NewParameterCodec(scheme),
		codecs,
	)
	noConv := serializer.WithoutConversionCodecFactory{CodecFactory: codecs}

	kineStorageConfig, err := kine.NewKineStorageConfig(cfg, noConv.LegacyCodec(coordinationv1.SchemeGroupVersion))
	if err != nil {
		return nil, fmt.Errorf("unable to create Kine legacy storage config: %w", err)
	}

	leasesStorage, err := leases.NewLeasesREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for coordination v1 leases: %w", err)
	}

	apiGroupInfo.VersionedResourcesStorageMap["v1"] = map[string]rest.Storage{
		"leases": leasesStorage,
	}

	return &apiGroupInfo, nil
}

func setupStorageAPIGroupInfo(cfg *config.KommodityConfig,
	scheme *runtime.Scheme,
	codecs serializer.CodecFactory) (*genericapiserver.APIGroupInfo, error) {
	apiGroupInfo := genericapiserver.NewDefaultAPIGroupInfo(
		storagev1.GroupName,
		scheme,
		runtime.NewParameterCodec(scheme),
		codecs,
	)
	noConv := serializer.WithoutConversionCodecFactory{CodecFactory: codecs}

	kineStorageConfig, err := kine.NewKineStorageConfig(cfg, noConv.LegacyCodec(storagev1.SchemeGroupVersion))
	if err != nil {
		return nil, fmt.Errorf("unable to create Kine legacy storage config: %w", err)
	}

	volumeAttachmentStorage, err := storage.NewVolumeAttachmentREST(*kineStorageConfig, *scheme)
	if err != nil {
		return nil, fmt.Errorf("unable to create REST storage service for storage v1 volumeattachments: %w", err)
	}

	apiGroupInfo.VersionedResourcesStorageMap["v1"] = map[string]rest.Storage{
		"volumeattachments": volumeAttachmentStorage,
	}

	return &apiGroupInfo, nil
}
