package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kommodity-io/kommodity/pkg/logging"
	"go.uber.org/zap"
	"k8s.io/apiextensions-apiserver/pkg/apihelpers"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
)

const (
	// crdReadyPollInterval is how often CRDs and discovery are checked.
	crdReadyPollInterval = 500 * time.Millisecond
	// crdReadyTimeout bounds the wait once every CRD has been applied.
	crdReadyTimeout = 2 * time.Minute
)

// CRDDiscovery is the part of the discovery client WaitForCRDs needs. It is
// the call controller-runtime's RESTMapper builds its first mapping from.
type CRDDiscovery interface {
	ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error)
}

// WaitForCRDs blocks until every named CRD is Established and every version
// it serves is in discovery. Call it after the CRDs were applied: on an
// existing database the CRDs of the previous release are already Established,
// so an earlier call can pass on versions that are about to be replaced.
//
// Failed requests are retried. After crdReadyTimeout it returns
// ErrCRDsNotReady with what was still missing.
func WaitForCRDs(ctx context.Context,
	client dynamic.Interface,
	discoveryClient CRDDiscovery,
	names []string) error {
	return newCRDWaiter(client, discoveryClient, names).wait(ctx, crdReadyPollInterval, crdReadyTimeout)
}

type crdWaiter struct {
	client    dynamic.Interface
	discovery CRDDiscovery

	// notEstablished are the names of the CRDs not seen as Established yet.
	notEstablished []string
	// served are the kinds the Established CRDs serve, per version.
	served []schema.GroupVersionKind
	// notDiscovered are the served kinds the last discovery call lacked.
	notDiscovered []schema.GroupVersionKind
	// lastErr joins the failed requests of the last check.
	lastErr error
}

func newCRDWaiter(client dynamic.Interface, discoveryClient CRDDiscovery, names []string) *crdWaiter {
	return &crdWaiter{
		client:         client,
		discovery:      discoveryClient,
		notEstablished: slices.Clone(names),
	}
}

func (w *crdWaiter) wait(ctx context.Context, interval time.Duration, timeout time.Duration) error {
	logger := logging.FromContext(ctx)
	logger.Info("Waiting for CRDs to be established and in discovery", zap.Int("count", len(w.notEstablished)))

	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true,
		func(ctx context.Context) (bool, error) {
			return w.check(ctx), nil
		})
	if err != nil {
		return fmt.Errorf("%w: not established: %v, not in discovery: %v: %w",
			ErrCRDsNotReady, w.notEstablished, w.notDiscovered, errors.Join(err, w.lastErr))
	}

	logger.Info("All CRDs are established and in discovery", zap.Int("servedKinds", len(w.served)))

	return nil
}

// check reports whether every CRD is Established and in discovery.
func (w *crdWaiter) check(ctx context.Context) bool {
	w.lastErr = nil

	w.checkEstablished(ctx)

	if len(w.notEstablished) > 0 {
		return false
	}

	w.checkDiscovery()

	return len(w.notDiscovered) == 0
}

// checkEstablished moves CRDs that became Established from notEstablished to
// served.
func (w *crdWaiter) checkEstablished(ctx context.Context) {
	w.notEstablished = slices.DeleteFunc(w.notEstablished, func(name string) bool {
		crd, err := w.getCRD(ctx, name)
		if err != nil {
			w.lastErr = errors.Join(w.lastErr, err)

			return false
		}

		if !apihelpers.IsCRDConditionTrue(crd, apiextensionsv1.Established) {
			return false
		}

		for _, version := range crd.Spec.Versions {
			if version.Served {
				w.served = append(w.served, schema.GroupVersionKind{
					Group: crd.Spec.Group, Version: version.Name, Kind: crd.Spec.Names.Kind,
				})
			}
		}

		return true
	})
}

func (w *crdWaiter) getCRD(ctx context.Context, name string) (*apiextensionsv1.CustomResourceDefinition, error) {
	obj, err := w.client.Resource(crdGVR()).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get CRD %s: %w", name, err)
	}

	crd := &apiextensionsv1.CustomResourceDefinition{}

	err = runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, crd)
	if err != nil {
		return nil, fmt.Errorf("failed to convert CRD %s: %w", name, err)
	}

	return crd, nil
}

// checkDiscovery updates notDiscovered. Discovery can fail for some groups
// and still return the others, so an error alone does not fail the check.
func (w *crdWaiter) checkDiscovery() {
	_, resourceLists, err := w.discovery.ServerGroupsAndResources()
	if err != nil {
		w.lastErr = fmt.Errorf("failed to discover API resources: %w", err)
	}

	discovered := make(map[schema.GroupVersionKind]struct{})

	for _, list := range resourceLists {
		for _, resource := range list.APIResources {
			discovered[schema.FromAPIVersionAndKind(list.GroupVersion, resource.Kind)] = struct{}{}
		}
	}

	w.notDiscovered = slices.DeleteFunc(slices.Clone(w.served), func(gvk schema.GroupVersionKind) bool {
		_, found := discovered[gvk]

		return found
	})
}

func crdGVR() schema.GroupVersionResource {
	return apiextensionsv1.SchemeGroupVersion.WithResource("customresourcedefinitions")
}
