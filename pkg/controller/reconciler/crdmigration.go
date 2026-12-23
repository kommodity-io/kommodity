package reconciler

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"go.uber.org/zap"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/cluster-api/controllers/crdmigrator"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// crdMigrationConcurrency is one, as in upstream CAPI: a migration patches
// every object of a CRD, and several at once could overwhelm the API server.
const crdMigrationConcurrency = 1

// SetupCRDMigration adds CAPI's CRD migrator for the given CRDs. The migrator
// rewrites every object that may be stored in an older version, and then sets
// status.storedVersions to the current storage version alone. A later release
// can only drop an API version that is no longer listed there.
//
// It runs in every process, without a switch, because it does not move the
// point of no return. That point is earlier: when this process applied the
// CRDs at startup, before any controller ran, the API server added the new
// storage version to status.storedVersions. From then on a release that does
// not know that version cannot start, because the API server refuses its CRDs.
// Going back to such a release needs a database backup from before the
// upgrade. Releases that know both versions can still read the database.
//
// Nothing records progress other than status.storedVersions, which is written
// after the last object of a CRD. A process that stops halfway starts that CRD
// again, and rewriting an object that is already current writes nothing.
// Replicas can migrate at the same time for the same reason.
//
// The rewrite is an empty patch. It ignores pausing, and it changes neither
// spec nor generation, so it starts no rollout.
func SetupCRDMigration(ctx context.Context,
	manager ctrl.Manager,
	crds []apiextensionsv1.CustomResourceDefinition) error {
	logger := zapr.NewLogger(logging.FromContext(ctx))

	err := (&crdmigrator.CRDMigrator{
		Client:    manager.GetClient(),
		APIReader: manager.GetAPIReader(),
		Config:    crdMigrationConfig(crds),
	}).SetupWithManager(ctx, manager, controller.Options{
		MaxConcurrentReconciles: crdMigrationConcurrency,
		// The migrator's messages do not name the CRD.
		LogConstructor: func(request *reconcile.Request) logr.Logger {
			if request == nil {
				return logger
			}

			return logger.WithValues("crd", request.Name)
		},
	})
	if err != nil {
		return fmt.Errorf("failed to setup CRD migrator: %w", err)
	}

	logging.FromContext(ctx).Info("CRD migration set up", zap.Int("crds", len(crds)))

	return nil
}

// crdMigrationConfig covers every CRD Kommodity applies, so a CRD that gains a
// version later is migrated as well. The Talos providers ship a migrator each,
// but all of them use the same controller name, which one process cannot
// register twice.
//
// Objects are listed live, because a list from a stale cache could miss one.
// CRDs with a status subresource are rewritten through it: webhooks do not run
// there, so they cannot refuse an object that was valid when it was written.
func crdMigrationConfig(
	crds []apiextensionsv1.CustomResourceDefinition) map[client.Object]crdmigrator.ByObjectConfig {
	migrations := make(map[client.Object]crdmigrator.ByObjectConfig, len(crds))

	for _, crd := range crds {
		for _, version := range crd.Spec.Versions {
			if !version.Storage {
				continue
			}

			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(schema.GroupVersionKind{
				Group: crd.Spec.Group, Version: version.Name, Kind: crd.Spec.Names.Kind,
			})

			migrations[obj] = crdmigrator.ByObjectConfig{
				UseStatusForStorageVersionMigration: version.Subresources != nil && version.Subresources.Status != nil,
			}
		}
	}

	return migrations
}
