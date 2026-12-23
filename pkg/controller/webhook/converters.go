package webhook

import (
	"context"
	"fmt"

	controlplanev1alpha3 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	runtimev1 "sigs.k8s.io/cluster-api/api/runtime/v1beta2"
	capi_conversion "sigs.k8s.io/cluster-api/core/webhooks/conversion"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/conversion"
)

// setupAPIVersionGetters tells the CAPI and Talos conversions which version an object reference
// points at. A v1beta1 reference carries an apiVersion and a v1beta2 one only an API group, so
// without this every read of a v1beta1 or v1alpha3 object fails.
func setupAPIVersionGetters(mapper meta.RESTMapper) {
	capi_conversion.SetAPIVersionGetter(func(_ context.Context, groupKind schema.GroupKind) (string, error) {
		return preferredAPIVersion(mapper, groupKind)
	})

	controlplanev1alpha3.SetAPIVersionGetter(func(groupKind schema.GroupKind) (string, error) {
		return preferredAPIVersion(mapper, groupKind)
	})
}

func preferredAPIVersion(mapper meta.RESTMapper, groupKind schema.GroupKind) (string, error) {
	mapping, err := mapper.RESTMapping(groupKind)
	if err != nil {
		return "", fmt.Errorf("failed to find the served version of %s: %w", groupKind, err)
	}

	return mapping.GroupVersionKind.GroupVersion().String(), nil
}

// setupCAPIConverters registers the converters of the CAPI kinds that have no admission webhook in
// Kommodity. The other kinds get theirs when their webhook is set up. A kind without a converter
// cannot be read once its stored version differs from the requested one.
func setupCAPIConverters(manager ctrl.Manager) error {
	type newConverter func(*runtime.Scheme) (conversion.Converter, error)

	converters := map[schema.GroupKind]newConverter{
		clusterv1.GroupVersion.WithKind("MachineDrainRule").GroupKind(): capi_conversion.MachineDrainRule,
		clusterv1.GroupVersion.WithKind("MachinePool").GroupKind():      capi_conversion.MachinePool,
		ipamv1.GroupVersion.WithKind("IPAddress").GroupKind():           capi_conversion.IPAddress,
		ipamv1.GroupVersion.WithKind("IPAddressClaim").GroupKind():      capi_conversion.IPAddressClaim,
		runtimev1.GroupVersion.WithKind("ExtensionConfig").GroupKind():  capi_conversion.ExtensionConfig,
	}

	for groupKind, newConverterFor := range converters {
		converter, err := newConverterFor(manager.GetScheme())
		if err != nil {
			return fmt.Errorf("failed to create converter for %s: %w", groupKind, err)
		}

		err = manager.GetConverterRegistry().RegisterConverter(groupKind, converter)
		if err != nil {
			return fmt.Errorf("failed to register converter for %s: %w", groupKind, err)
		}
	}

	return nil
}
