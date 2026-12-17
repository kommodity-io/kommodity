package apiserver

import (
	"fmt"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	genericregistry "k8s.io/apiserver/pkg/registry/generic"
	genericapiserver "k8s.io/apiserver/pkg/server"
	apiserverstorage "k8s.io/apiserver/pkg/server/storage"

	"k8s.io/apiserver/pkg/authorization/authorizer"
	admissionregistrationrest "k8s.io/kubernetes/pkg/registry/admissionregistration/rest"
	appsrest "k8s.io/kubernetes/pkg/registry/apps/rest"
	authorizationrest "k8s.io/kubernetes/pkg/registry/authorization/rest"
	batchrest "k8s.io/kubernetes/pkg/registry/batch/rest"
	coordinationrest "k8s.io/kubernetes/pkg/registry/coordination/rest"
	corerest "k8s.io/kubernetes/pkg/registry/core/rest"
	networkingrest "k8s.io/kubernetes/pkg/registry/networking/rest"
	rbacrest "k8s.io/kubernetes/pkg/registry/rbac/rest"
	storagerest "k8s.io/kubernetes/pkg/registry/storage/rest"

	"github.com/kommodity-io/kommodity/pkg/libkapi/storage"
)

const (
	// defaultEventTTL matches upstream kube-apiserver's default --event-ttl.
	defaultEventTTL = 1 * time.Hour

	resourceValidatingAdmissionPolicies       = "validatingadmissionpolicies"
	resourceValidatingAdmissionPolicyBindings = "validatingadmissionpolicybindings"
)

// restStorageProvider is the uniform shape every upstream
// k8s.io/kubernetes/pkg/registry/<group>/rest aggregator satisfies: given a
// resource-enablement source and a RESTOptionsGetter, it builds the REST
// storage for its entire API group.
type restStorageProvider interface {
	NewRESTStorage(resourceConfig apiserverstorage.APIResourceConfigSource,
		restOptionsGetter genericregistry.RESTOptionsGetter) (genericapiserver.APIGroupInfo, error)
}

// StandardAPIGroup pairs an upstream restStorageProvider with the group name
// used to pick its storage codec version and, for core v1, install path.
type StandardAPIGroup struct {
	displayName string
	groupName   string
	provider    restStorageProvider
	legacy      bool
	// disabledResources are resources of the group's resolved version that
	// stay unserved - see DisableUnservedResources.
	disabledResources []string
	// version is filled in by ResolveStandardGroupVersions.
	version schema.GroupVersion
}

// StandardAPIGroups returns the standard Kubernetes API groups
// InstallStandardAPIGroups wires storage for: core v1, apps/v1, batch/v1,
// rbac.authorization.k8s.io/v1, authorization.k8s.io/v1,
// admissionregistration.k8s.io/v1, networking.k8s.io, storage.k8s.io,
// coordination.k8s.io. Each provider comes from an upstream
// k8s.io/kubernetes/pkg/registry/<group>/rest
// aggregator instead of hand-written REST storage (see the PRD's "Reusing
// upstream registry storage" section). That upstream code is built against
// the k8s.io/kubernetes/pkg/api/legacyscheme global (populated in
// scheme.go), not a scheme private to this Server - see the PRD's
// "legacyscheme global singleton" risk note.
//
// authz is threaded in from the same instance SetupAPIServerConfig assigns to
// genericServerConfig.Authorization.Authorizer, so the rbac.authorization.k8s.io
// group's bootstrap-roles behavior and the authorization.k8s.io access reviews
// agree with the server's actual authorizer instead of independently
// constructing their own default.
func StandardAPIGroups(authz authorizer.Authorizer) []StandardAPIGroup {
	return []StandardAPIGroup{
		{
			displayName: "core v1", groupName: corev1.GroupName,
			provider: &corerest.GenericConfig{EventTTL: defaultEventTTL}, legacy: true,
		},
		{displayName: "apps/v1", groupName: appsv1.GroupName, provider: appsrest.StorageProvider{}},
		{displayName: "batch/v1", groupName: batchv1.GroupName, provider: batchrest.RESTStorageProvider{}},
		{
			displayName: "rbac.authorization.k8s.io", groupName: rbacv1.GroupName,
			provider: rbacrest.RESTStorageProvider{Authorizer: authz},
		},
		{
			displayName: "authorization.k8s.io", groupName: authorizationv1.GroupName,
			provider: authorizationrest.RESTStorageProvider{Authorizer: authz, RuleResolver: ruleResolverFor(authz)},
		},
		{
			// Only the webhook configurations are served: the
			// ValidatingAdmissionPolicy plugin isn't run (see
			// DefaultAdmissionPlugins), so serving policies would store
			// them without ever enforcing them. DiscoveryClient is only
			// consulted by that policy storage; it must be set if the
			// policy resources are ever enabled.
			displayName: "admissionregistration.k8s.io", groupName: admissionregistrationv1.GroupName,
			provider: admissionregistrationrest.RESTStorageProvider{Authorizer: authz},
			disabledResources: []string{
				resourceValidatingAdmissionPolicies,
				resourceValidatingAdmissionPolicyBindings,
			},
		},
		{displayName: "networking.k8s.io", groupName: networkingv1.GroupName, provider: networkingrest.RESTStorageProvider{}},
		{displayName: "storage.k8s.io", groupName: storagev1.GroupName, provider: storagerest.RESTStorageProvider{}},
		{
			displayName: "coordination.k8s.io", groupName: coordinationv1.GroupName,
			provider: coordinationrest.RESTStorageProvider{},
		},
	}
}

// ResolveStandardGroupVersions fills in each group's single GA (highest-
// priority) version from scheme, so callers resolve it exactly once instead
// of every consumer re-querying the scheme per group.
//
// Only the GA version is enabled, deliberately - some of these groups (e.g.
// networking.k8s.io, storage.k8s.io) also have resources that only exist at
// a beta/alpha version (IPAddress, VolumeAttributesClass); a codec built to
// cover multiple versions of the same group runs into a genuine ambiguity in
// k8s.io/apimachinery's GroupVersioner (a beta-only kind resolves against
// whichever version is first in the list, not the version it actually
// exists at) that isn't worth working around for a first cut. Sticking to
// one version per group keeps every codec unambiguous.
func ResolveStandardGroupVersions(scheme *runtime.Scheme, groups []StandardAPIGroup) error {
	for groupIndex := range groups {
		versions := scheme.PrioritizedVersionsForGroup(groups[groupIndex].groupName)
		if len(versions) == 0 {
			return fmt.Errorf("%w: %q", ErrGroupVersionNotRegistered, groups[groupIndex].groupName)
		}

		groups[groupIndex].version = versions[0]
	}

	return nil
}

// GroupVersions extracts each group's resolved version, in order.
func GroupVersions(groups []StandardAPIGroup) []schema.GroupVersion {
	versions := make([]schema.GroupVersion, len(groups))
	for i, group := range groups {
		versions[i] = group.version
	}

	return versions
}

// DisableUnservedResources turns off each group's disabledResources in
// resourceConfig. SetupAPIServerConfig enables whole versions, which enables
// every resource in them; this narrows that back down. Every delegate config
// shares the same resourceConfig, so the resources stay unserved server-wide.
// Must run after ResolveStandardGroupVersions and before
// InstallStandardAPIGroups.
func DisableUnservedResources(resourceConfig *apiserverstorage.ResourceConfig, groups []StandardAPIGroup) {
	for _, group := range groups {
		for _, resource := range group.disabledResources {
			resourceConfig.DisableResources(group.version.WithResource(resource))
		}
	}
}

// InstallStandardAPIGroups wires REST storage for every entry in groups onto
// genericServer. Each group's storage codec is pinned to its resolved GA
// version (see ResolveStandardGroupVersions) - not every version the scheme
// knows about - to keep encoding unambiguous.
func InstallStandardAPIGroups(
	genericServer *genericapiserver.GenericAPIServer,
	groups []StandardAPIGroup,
	codecs serializer.CodecFactory,
	resourceConfig apiserverstorage.APIResourceConfigSource,
	storageEndpoints []string,
) error {
	noConv := serializer.WithoutConversionCodecFactory{CodecFactory: codecs}

	for _, group := range groups {
		rog := storage.NewRESTOptionsGetter(noConv.LegacyCodec(group.version), storageEndpoints)

		info, err := group.provider.NewRESTStorage(resourceConfig, rog)
		if err != nil {
			return fmt.Errorf("failed to build %s REST storage: %w", group.displayName, err)
		}

		if group.legacy {
			err = genericServer.InstallLegacyAPIGroup("/api", &info)
		} else {
			err = genericServer.InstallAPIGroup(&info)
		}

		if err != nil {
			return fmt.Errorf("failed to install %s API group: %w", group.displayName, err)
		}
	}

	return nil
}
