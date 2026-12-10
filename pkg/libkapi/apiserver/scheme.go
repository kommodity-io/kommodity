package apiserver

import (
	"fmt"
	"sync"

	apiextensionsinternal "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/apis/audit"
	apiregistration "k8s.io/kube-aggregator/pkg/apis/apiregistration"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"

	// legacyscheme.Scheme is a package-level singleton that the blank imports
	// below populate with the standard Kubernetes API groups as a side effect;
	// registry.go wires REST storage for these groups using upstream aggregator
	// functions built against this exact global scheme, so NewScheme extends it
	// in place rather than maintaining a separate copy. See the PRD's
	// "legacyscheme global singleton" risk note.
	"k8s.io/kubernetes/pkg/api/legacyscheme"
	// Registers admissionregistration.k8s.io/v1 types (ValidatingWebhookConfiguration, ...) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/admissionregistration/install"
	// Registers apps/v1 types (Deployment, StatefulSet, ...) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/apps/install"
	// Registers authorization.k8s.io/v1 types (SelfSubjectAccessReview, ...) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/authorization/install"
	// Registers batch/v1 types (Job, CronJob) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/batch/install"
	// Registers coordination.k8s.io/v1 types (Lease) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/coordination/install"
	// Registers core/v1 types (Namespace, Secret, ConfigMap, ...) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/core/install"
	// Registers networking.k8s.io types (NetworkPolicy, Ingress, ...) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/networking/install"
	// Registers rbac.authorization.k8s.io/v1 types (Role, RoleBinding, ...) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/rbac/install"
	// Registers storage.k8s.io types (StorageClass, VolumeAttachment, ...) into legacyscheme.Scheme.
	_ "k8s.io/kubernetes/pkg/apis/storage/install"
)

// schemeMu serializes mutation of the legacyscheme.Scheme singleton.
// runtime.Scheme's AddKnownTypeWithName isn't safe for concurrent callers
// (it writes directly into the scheme's internal maps), and
// legacyscheme.Scheme itself is shared across every NewScheme call (see the
// import comment below), so the lock must be package-level too. The parent
// libkapi package's newMu already serializes NewScheme's only production
// caller (libkapi.New), but its spike_test.go also calls NewScheme directly,
// bypassing that lock - keeping this one here makes NewScheme safe on its
// own regardless of caller.
//
// schemeOnce runs standard AddToScheme calls exactly once. Go 1.27 makes
// concurrent map read and map write a fatal error; AddToScheme writes the
// shared scheme's maps even when types are already registered, so
// parallel tests calling NewScheme while a server serves requests (which
// reads scheme maps without a lock) would crash without this.
//
//nolint:gochecknoglobals // guards legacyscheme.Scheme, itself a package-level singleton.
var (
	schemeMu      sync.Mutex
	schemeOnce    sync.Once
	errSchemeInit error
)

// NewScheme returns the shared runtime.Scheme and CodecFactory used across the
// entire delegation chain: the standard-API delegate, the CRD server, and the
// aggregator.
//
// It extends legacyscheme.Scheme (already populated with core/apps/batch/rbac/
// networking/storage by the blank imports above) with the apiextensions and
// apiregistration types the CRD and aggregation layers need, plus any extra
// types the caller supplied via WithScheme.
func NewScheme(extra *runtime.Scheme) (*runtime.Scheme, serializer.CodecFactory, error) {
	schemeMu.Lock()
	defer schemeMu.Unlock()

	scheme := legacyscheme.Scheme

	// Register standard types once — see the schemeOnce comment above.
	schemeOnce.Do(func() {
		addFuncs := []struct {
			name string
			fn   func(*runtime.Scheme) error
		}{
			{"apiextensionsinternal.AddToScheme", apiextensionsinternal.AddToScheme},
			{"apiextensionsv1.AddToScheme", apiextensionsv1.AddToScheme},
			{"apiregistration.AddToScheme", apiregistration.AddToScheme},
			{"apiregistrationv1.AddToScheme", apiregistrationv1.AddToScheme},
			{"metav1.AddMetaToScheme", metav1.AddMetaToScheme},
			{"audit.AddToScheme", audit.AddToScheme},
		}

		for _, add := range addFuncs {
			err := add.fn(scheme)
			if err != nil {
				errSchemeInit = fmt.Errorf("failed to add %s to scheme: %w", add.name, err)

				return
			}
		}
	})

	if errSchemeInit != nil {
		return nil, serializer.CodecFactory{}, errSchemeInit
	}

	err := addExtraTypes(scheme, extra)
	if err != nil {
		return nil, serializer.CodecFactory{}, err
	}

	codecs := serializer.NewCodecFactory(scheme)

	return scheme, codecs, nil
}

// addExtraTypes registers every known type of extra onto scheme.
func addExtraTypes(scheme *runtime.Scheme, extra *runtime.Scheme) error {
	if extra == nil {
		return nil
	}

	for gvk := range extra.AllKnownTypes() {
		obj, err := extra.New(gvk)
		if err != nil {
			return fmt.Errorf("failed to instantiate caller-supplied type %s: %w", gvk, err)
		}

		scheme.AddKnownTypeWithName(gvk, obj)
	}

	return nil
}
