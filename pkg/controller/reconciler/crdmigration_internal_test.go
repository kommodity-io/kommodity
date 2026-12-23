package reconciler

import (
	"context"
	"testing"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/provider"
	cabptmigration "github.com/siderolabs/cluster-api-bootstrap-provider-talos/controllers/crdmigration"
	cacpptmigration "github.com/siderolabs/cluster-api-control-plane-provider-talos/controllers/crdmigration"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/cluster-api/controllers/crdmigrator"
	"sigs.k8s.io/cluster-api/util/contract"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// TestCRDMigrationConfigNamesEveryCRD: the migrator derives the CRD name from
// the kind and skips CRDs it has no config for, so a wrong name would leave a
// CRD unmigrated without an error.
func TestCRDMigrationConfigNamesEveryCRD(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, provider.AddAllProvidersToScheme(scheme))

	cache, err := provider.NewProviderCache(scheme)
	require.NoError(t, err)
	require.NoError(t, cache.LoadCache(context.Background(), &config.KommodityConfig{
		InfrastructureProviders: config.GetAllProviders(),
	}))

	crds, err := cache.CRDs()
	require.NoError(t, err)
	require.NotEmpty(t, crds)

	got := migrationsByCRDName(t, scheme, crdMigrationConfig(crds))

	names := make([]string, 0, len(got))
	for name := range got {
		names = append(names, name)
	}

	assert.ElementsMatch(t, cache.CRDNames(), names)

	// The Talos providers know how their own CRDs have to be migrated.
	for _, upstream := range []map[client.Object]crdmigrator.ByObjectConfig{
		cabptmigration.Config(), cacpptmigration.Config(),
	} {
		assert.Subset(t, got, migrationsByCRDName(t, scheme, upstream))
	}
}

func migrationsByCRDName(t *testing.T,
	scheme *runtime.Scheme,
	migrations map[client.Object]crdmigrator.ByObjectConfig) map[string]crdmigrator.ByObjectConfig {
	t.Helper()

	byName := make(map[string]crdmigrator.ByObjectConfig, len(migrations))

	for obj, migration := range migrations {
		gvk, err := apiutil.GVKForObject(obj, scheme)
		require.NoError(t, err)

		byName[contract.CalculateCRDName(gvk.Group, gvk.Kind)] = migration
	}

	return byName
}
