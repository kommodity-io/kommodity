package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"

	"github.com/kommodity-io/kommodity/pkg/logging"
)

// resourceDiscoveryInterval is how often WaitForResourcesDiscoverable
// re-checks discovery.
const resourceDiscoveryInterval = 500 * time.Millisecond

// ApplyResources applies every cached provider CRD and webhook
// configuration, pointing their webhooks at webhookURL with webhookCRT as
// caBundle. It also forces the conversion-webhook caBundle of CRDs that
// already exist to webhookCRT, since applying them doesn't refresh it.
func (pc *Cache) ApplyResources(
	ctx context.Context,
	webhookURL string,
	webhookCRT []byte,
	client *dynamic.DynamicClient,
) error {
	err := pc.ApplyCRDProviders(ctx, webhookURL, webhookCRT, client)
	if err != nil {
		return fmt.Errorf("failed to apply all provider CRDs: %w", err)
	}

	err = pc.ReconcileConversionCABundles(ctx, client, webhookURL, webhookCRT)
	if err != nil {
		return fmt.Errorf("failed to reconcile conversion caBundles: %w", err)
	}

	err = pc.ApplyWebhookProviders(ctx, webhookURL, webhookCRT, client)
	if err != nil {
		return fmt.Errorf("failed to apply all provider webhooks: %w", err)
	}

	return nil
}

// WaitForResourcesDiscoverable blocks until every cached provider group, and
// every group in additionalGroupKinds, is served with every one of its kinds,
// so controllers watching these resources can start. It fails on a discovery
// error, or when ctx is done.
func (pc *Cache) WaitForResourcesDiscoverable(
	ctx context.Context,
	discoveryClient discovery.DiscoveryInterface,
	additionalGroupKinds map[string][]string,
) error {
	logger := logging.FromContext(ctx)

	groupResources := maps.Clone(pc.GetProviderGroupResources())
	maps.Copy(groupResources, additionalGroupKinds)

	validator := validatingResources{
		providerGroupResources: groupResources,
		providerGroups:         slices.Collect(maps.Keys(groupResources)),
	}

	logger.Info("Waiting for CRD discovery", zap.Strings("apiGroups", validator.providerGroups))

	for {
		apiResources, err := discoveryClient.ServerPreferredResources()
		if err != nil {
			return fmt.Errorf("failed to discover server groups: %w", err)
		}

		apiGroupNames, err := getAPIGroupNamesFromAPIResourceLists(apiResources)
		if err != nil {
			return fmt.Errorf("failed to get API group names from API resource lists: %w", err)
		}

		logger.Info("Discovered API groups", zap.Any("groups", apiGroupNames))

		if validator.hasSameAPIGroups(apiGroupNames) && validator.hasSameAPIGroupResources(apiResources) {
			logger.Info("All provider CRDs are available",
				zap.Strings("expectedGroups", validator.providerGroups),
				zap.Any("discoveredGroups", apiGroupNames))

			return nil
		}

		logger.Info("Not all provider CRDs are available yet, waiting...",
			zap.Int("expectedCount", len(validator.providerGroups)),
			zap.Strings("expectedGroups", validator.providerGroups),
			zap.Any("discoveredGroups", apiGroupNames))

		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting for provider CRDs: %w", ctx.Err())
		case <-time.After(resourceDiscoveryInterval):
		}
	}
}

type validatingResources struct {
	providerGroupResources map[string][]string
	providerGroups         []string
}

func (v *validatingResources) hasSameAPIGroups(apiGroupNames []string) bool {
	return containsAll(apiGroupNames, v.providerGroups)
}

func (v *validatingResources) hasSameAPIGroupResources(apiGroupResources []*metav1.APIResourceList) bool {
	apiGroupResourcesMap := make(map[string][]string)

	for _, group := range apiGroupResources {
		groupVersion, err := schema.ParseGroupVersion(group.GroupVersion)
		if err != nil {
			return false
		}

		resourceKinds := make([]string, len(group.APIResources))
		for i, resource := range group.APIResources {
			resourceKinds[i] = resource.Kind
		}

		apiGroupResourcesMap[groupVersion.Group] = append(apiGroupResourcesMap[groupVersion.Group], resourceKinds...)
	}

	for group, resources := range v.providerGroupResources {
		apiGroupResources := apiGroupResourcesMap[group]

		if !containsAll(apiGroupResources, resources) {
			return false
		}
	}

	return true
}

func getAPIGroupNamesFromAPIResourceLists(apiGroupResourcesList []*metav1.APIResourceList) ([]string, error) {
	apiGroupNames := make([]string, 0)

	for _, group := range apiGroupResourcesList {
		if group == nil {
			continue
		}

		groupVersion, err := schema.ParseGroupVersion(group.GroupVersion)
		if err != nil {
			return nil, fmt.Errorf("failed to parse group version %q: %w", group.GroupVersion, err)
		}

		if slices.Contains(apiGroupNames, groupVersion.Group) {
			// We could have multiple versions for the same group, skip duplicates
			continue
		}

		apiGroupNames = append(apiGroupNames, groupVersion.Group)
	}

	return apiGroupNames, nil
}

// containsAll checks if all elements in 'need' are present in 'have'.
func containsAll[T comparable](have []T, need []T) bool {
	if len(need) == 0 {
		return true
	}

	set := make(map[T]struct{}, len(have))
	for _, x := range have {
		set[x] = struct{}{}
	}

	for _, y := range need {
		if _, ok := set[y]; !ok {
			return false
		}
	}

	return true
}
