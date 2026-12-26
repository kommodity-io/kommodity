package kine_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/kine"
	"github.com/kommodity-io/kommodity/pkg/libkapi/storage"
)

const eventLeaseTTLSeconds = 3600

func storedObject(kind string, namespace string, name string) string {
	namespaceField := ""
	if namespace != "" {
		namespaceField = `,"namespace":"` + namespace + `"`
	}

	return `{"kind":"` + kind + `","apiVersion":"v1","metadata":{"name":"` + name + `"` + namespaceField + `}}`
}

// TestMigrateNamespacedKeys seeds a real Kine instance with the old
// namespace-less key layout and checks the migration moves exactly the
// right keys, preserves values and leases, and is idempotent.
func TestMigrateNamespacedKeys(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	endpoint, kineKV := startKine(ctx, t)

	configMap := storedObject("ConfigMap", "team-a", "app-config")
	secret := storedObject("Secret", "team-b", "creds")
	event := storedObject("Event", "team-a", "evt")
	alreadyMigrated := storedObject("ConfigMap", "team-a", "already-migrated")
	namespace := storedObject("Namespace", "", "team-a")
	withoutNamespace := storedObject("Role", "", "orphan")
	halfMigrated := storedObject("Secret", "team-c", "half")

	lease, err := clientv3.NewLease(kvClient(t, endpoint)).Grant(ctx, eventLeaseTTLSeconds)
	require.NoError(t, err)

	create(ctx, t, kineKV, "/registry/configmaps/app-config", configMap)
	create(ctx, t, kineKV, "/registry/secrets/creds", secret)
	create(ctx, t, kineKV, "/registry/events/evt", event, clientv3.WithLease(lease.ID))
	create(ctx, t, kineKV, "/registry/configmaps/team-a/already-migrated", alreadyMigrated)
	create(ctx, t, kineKV, "/registry/namespaces/team-a", namespace)
	create(ctx, t, kineKV, "/registry/roles/orphan", withoutNamespace)
	// An earlier run was interrupted between creating the new key and
	// deleting the old one.
	create(ctx, t, kineKV, "/registry/secrets/half", halfMigrated)
	create(ctx, t, kineKV, "/registry/secrets/team-c/half", halfMigrated)

	cfg := &config.KommodityConfig{KineURI: endpoint}

	for run := 1; run <= 2; run++ {
		require.NoError(t, kine.MigrateNamespacedKeys(ctx, cfg), "migration run %d", run)

		assertValue(ctx, t, kineKV, "/registry/configmaps/team-a/app-config", configMap)
		assertValue(ctx, t, kineKV, "/registry/secrets/team-b/creds", secret)
		assertValue(ctx, t, kineKV, "/registry/events/team-a/evt", event)
		assertValue(ctx, t, kineKV, "/registry/secrets/team-c/half", halfMigrated)
		assertAbsent(ctx, t, kineKV, "/registry/configmaps/app-config")
		assertAbsent(ctx, t, kineKV, "/registry/secrets/creds")
		assertAbsent(ctx, t, kineKV, "/registry/events/evt")
		assertAbsent(ctx, t, kineKV, "/registry/secrets/half")

		assertValue(ctx, t, kineKV, "/registry/configmaps/team-a/already-migrated", alreadyMigrated)
		assertValue(ctx, t, kineKV, "/registry/namespaces/team-a", namespace)
		assertValue(ctx, t, kineKV, "/registry/roles/orphan", withoutNamespace)
	}

	eventEntry, err := kineKV.Get(ctx, "/registry/events/team-a/evt")
	require.NoError(t, err)
	require.Len(t, eventEntry.Kvs, 1)
	assert.NotZero(t, eventEntry.Kvs[0].GetLease(), "migrated Events must keep expiring")
}

func startKine(ctx context.Context, t *testing.T) (string, clientv3.KV) {
	t.Helper()

	handle, err := storage.Resolve(ctx, "sqlite://"+filepath.Join(t.TempDir(), "kine.db"))
	require.NoError(t, err)
	t.Cleanup(handle.Close)

	endpoints := handle.Endpoints()
	require.Len(t, endpoints, 1)

	return endpoints[0], kvClient(t, endpoints[0])
}

func kvClient(t *testing.T, endpoint string) *clientv3.Client {
	t.Helper()

	client, err := clientv3.New(clientv3.Config{
		Endpoints:   []string{endpoint},
		DialOptions: []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.Close()
	})

	return client
}

// create writes key the way the apiserver does - Kine rejects plain Puts.
func create(
	ctx context.Context,
	t *testing.T,
	kineKV clientv3.KV,
	key string,
	value string,
	opts ...clientv3.OpOption,
) {
	t.Helper()

	resp, err := kineKV.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", 0)).
		Then(clientv3.OpPut(key, value, opts...)).
		Commit()
	require.NoError(t, err)
	require.True(t, resp.Succeeded, "seeding %s", key)
}

func assertValue(ctx context.Context, t *testing.T, kineKV clientv3.KV, key string, value string) {
	t.Helper()

	resp, err := kineKV.Get(ctx, key)
	require.NoError(t, err)

	if assert.Len(t, resp.Kvs, 1, "expected %s to exist", key) {
		assert.JSONEq(t, value, string(resp.Kvs[0].GetValue()), "value of %s", key)
	}
}

func assertAbsent(ctx context.Context, t *testing.T, kineKV clientv3.KV, key string) {
	t.Helper()

	resp, err := kineKV.Get(ctx, key)
	require.NoError(t, err)
	assert.Empty(t, resp.Kvs, "expected %s to be gone", key)
}
