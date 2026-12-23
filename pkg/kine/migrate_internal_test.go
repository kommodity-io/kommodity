package kine

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/libkapi/storage"
)

const (
	testResourcePrefix = "/registry/configmaps/"
	testLegacyKey      = testResourcePrefix + "app-config"
	testNewKey         = testResourcePrefix + "team-a/app-config"
	testEventually     = 15 * time.Second
	testTick           = 50 * time.Millisecond
)

func testObject(version string) string {
	return `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"app-config","namespace":"team-a"},` +
		`"data":{"version":"` + version + `"}}`
}

func fastLockSettings(ttlSeconds int64) lockSettings {
	return lockSettings{ttlSeconds: ttlSeconds, renewInterval: 100 * time.Millisecond, retryInterval: testTick}
}

func TestMigrateKeyResolvesConflictingCopies(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// seed writes the keys in this order, so later writes have higher revisions.
		seed      []struct{ key, value string }
		wantValue string
	}{
		{
			name:      "an interrupted run already copied it",
			seed:      []struct{ key, value string }{{testNewKey, testObject("1")}, {testLegacyKey, testObject("1")}},
			wantValue: testObject("1"),
		},
		{
			name:      "the old-layout write is newer",
			seed:      []struct{ key, value string }{{testNewKey, testObject("1")}, {testLegacyKey, testObject("2")}},
			wantValue: testObject("2"),
		},
		{
			// An interrupted run read v1, an older replica then wrote v2,
			// and the run copied the stale v1 before it was interrupted.
			name:      "an interrupted run copied a version that was since replaced",
			seed:      []struct{ key, value string }{{testLegacyKey, testObject("2")}, {testNewKey, testObject("1")}},
			wantValue: testObject("2"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			client := startTestKine(ctx, t)

			for _, write := range test.seed {
				create(ctx, t, client, write.key, write.value)
			}

			moved, err := migrateKey(ctx, client, testResourcePrefix, get(ctx, t, client, testLegacyKey))
			require.NoError(t, err)
			assert.True(t, moved)

			assert.Nil(t, get(ctx, t, client, testLegacyKey))
			assert.JSONEq(t, test.wantValue, string(get(ctx, t, client, testNewKey).GetValue()))
		})
	}
}

// TestMigrateKeyMovesUpdatesMadeDuringTheMove: an older replica updates the
// old-layout key after it was read. Its newer version must win.
func TestMigrateKeyMovesUpdatesMadeDuringTheMove(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)

	create(ctx, t, client, testLegacyKey, testObject("1"))
	staleEntry := get(ctx, t, client, testLegacyKey)
	update(ctx, t, client, staleEntry, testObject("2"))

	moved, err := migrateKey(ctx, client, testResourcePrefix, staleEntry)
	require.NoError(t, err)
	assert.True(t, moved)

	assert.Nil(t, get(ctx, t, client, testLegacyKey))
	assert.JSONEq(t, testObject("2"), string(get(ctx, t, client, testNewKey).GetValue()))
}

// TestMigrateKeyUndoesCopyOfDeletedObject: an older replica deletes the
// object after it was read. That deletion is the most recent write, so the
// copy must not resurrect it.
func TestMigrateKeyUndoesCopyOfDeletedObject(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)

	create(ctx, t, client, testLegacyKey, testObject("1"))
	staleEntry := get(ctx, t, client, testLegacyKey)
	remove(ctx, t, client, staleEntry)

	_, err := migrateKey(ctx, client, testResourcePrefix, staleEntry)
	require.NoError(t, err)

	assert.Nil(t, get(ctx, t, client, testLegacyKey))
	assert.Nil(t, get(ctx, t, client, testNewKey), "a deleted object must not be resurrected")
}

// TestMigrateKeyFollowsNamespaceChange: under the old layout, writing a
// same-named object in another namespace replaced the earlier one. If that
// happens mid-move, the copy made for the replaced object must be undone.
func TestMigrateKeyFollowsNamespaceChange(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)

	otherNamespace := `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"app-config","namespace":"team-b"}}`

	create(ctx, t, client, testLegacyKey, testObject("1"))
	staleEntry := get(ctx, t, client, testLegacyKey)
	update(ctx, t, client, staleEntry, otherNamespace)

	moved, err := migrateKey(ctx, client, testResourcePrefix, staleEntry)
	require.NoError(t, err)
	assert.True(t, moved)

	assert.Nil(t, get(ctx, t, client, testLegacyKey))
	assert.Nil(t, get(ctx, t, client, testNewKey), "the replaced object's copy must be undone")
	assert.JSONEq(t, otherNamespace, string(get(ctx, t, client, testResourcePrefix+"team-b/app-config").GetValue()))
}

// TestMigrateKeyHandlesWritesJustBeforeTheDelete: an older replica writes the
// old-layout key after the migration last read it, right before the migration
// deletes it. Kine versions report a key that is already gone differently.
func TestMigrateKeyHandlesWritesJustBeforeTheDelete(t *testing.T) {
	t.Parallel()

	t.Run("a deletion is not undone by the copy", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		client := startTestKine(ctx, t)

		create(ctx, t, client, testLegacyKey, testObject("1"))
		entry := get(ctx, t, client, testLegacyKey)

		store := &interruptedDeleteKV{KV: client.KV, beforeDelete: func() {
			assert.NotNil(t, get(ctx, t, client, testNewKey), "the copy must exist by now")
			remove(ctx, t, client, entry)
		}}

		_, err := migrateKey(ctx, store, testResourcePrefix, entry)
		require.NoError(t, err)
		assert.Nil(t, store.beforeDelete, "the deletion must have been made")

		assert.Nil(t, get(ctx, t, client, testLegacyKey))
		assert.Nil(t, get(ctx, t, client, testNewKey), "a deleted object must not be resurrected")
	})

	t.Run("an update is moved", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		client := startTestKine(ctx, t)

		create(ctx, t, client, testLegacyKey, testObject("1"))
		entry := get(ctx, t, client, testLegacyKey)

		store := &interruptedDeleteKV{KV: client.KV, beforeDelete: func() {
			update(ctx, t, client, entry, testObject("2"))
		}}

		moved, err := migrateKey(ctx, store, testResourcePrefix, entry)
		require.NoError(t, err)
		assert.True(t, moved)

		assert.Nil(t, get(ctx, t, client, testLegacyKey))
		assert.JSONEq(t, testObject("2"), string(get(ctx, t, client, testNewKey).GetValue()))
	})
}

// interruptedDeleteKV runs beforeDelete once, right before the first
// transaction that deletes a key.
type interruptedDeleteKV struct {
	clientv3.KV

	beforeDelete func()
}

func (s *interruptedDeleteKV) Txn(ctx context.Context) clientv3.Txn {
	return &interruptedDeleteTxn{Txn: s.KV.Txn(ctx), store: s}
}

type interruptedDeleteTxn struct {
	clientv3.Txn

	store   *interruptedDeleteKV
	deletes bool
}

func (t *interruptedDeleteTxn) If(cmps ...clientv3.Cmp) clientv3.Txn {
	t.Txn = t.Txn.If(cmps...)

	return t
}

func (t *interruptedDeleteTxn) Then(ops ...clientv3.Op) clientv3.Txn {
	t.deletes = slices.ContainsFunc(ops, clientv3.Op.IsDelete)
	t.Txn = t.Txn.Then(ops...)

	return t
}

func (t *interruptedDeleteTxn) Else(ops ...clientv3.Op) clientv3.Txn {
	t.Txn = t.Txn.Else(ops...)

	return t
}

func (t *interruptedDeleteTxn) Commit() (*clientv3.TxnResponse, error) {
	if t.deletes && t.store.beforeDelete != nil {
		t.store.beforeDelete()
		t.store.beforeDelete = nil
	}

	return t.Txn.Commit() //nolint:wrapcheck // the wrapper must be transparent
}

// TestAlreadyDeleted covers the responses of both Kine versions, whichever one
// the build uses.
func TestAlreadyDeleted(t *testing.T) {
	t.Parallel()

	const (
		revision          = 7
		tombstoneRevision = 9
	)

	deleteResponse := func(prevKVs ...*mvccpb.KeyValue) *clientv3.TxnResponse {
		return &clientv3.TxnResponse{Succeeded: true, Responses: []*etcdserverpb.ResponseOp{{
			Response: &etcdserverpb.ResponseOp_ResponseDeleteRange{
				ResponseDeleteRange: &etcdserverpb.DeleteRangeResponse{PrevKvs: prevKVs},
			},
		}}}
	}
	failedCompare := func(kvs ...*mvccpb.KeyValue) *clientv3.TxnResponse {
		return &clientv3.TxnResponse{Succeeded: false, Responses: []*etcdserverpb.ResponseOp{{
			Response: &etcdserverpb.ResponseOp_ResponseRange{
				ResponseRange: &etcdserverpb.RangeResponse{Kvs: kvs},
			},
		}}}
	}

	tests := []struct {
		name string
		resp *clientv3.TxnResponse
		want bool
	}{
		{name: "v1.14.2 deleted it", resp: deleteResponse(&mvccpb.KeyValue{ModRevision: revision}), want: false},
		{
			name: "v1.14.2 found a tombstone",
			resp: deleteResponse(&mvccpb.KeyValue{ModRevision: tombstoneRevision}),
			want: true,
		},
		{name: "v0.17.10 deleted it", resp: deleteResponse(), want: false},
		{name: "v0.17.10 found no key", resp: failedCompare(), want: true},
		{
			name: "both found a newer version",
			resp: failedCompare(&mvccpb.KeyValue{ModRevision: tombstoneRevision}),
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, alreadyDeleted(test.resp, revision))
		})
	}
}

// TestAlreadyDeletedWithKine checks alreadyDeleted against the Kine version the
// build uses.
func TestAlreadyDeletedWithKine(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)

	create(ctx, t, client, testLegacyKey, testObject("1"))
	entry := get(ctx, t, client, testLegacyKey)

	deleteAt := func() *clientv3.TxnResponse {
		resp, err := client.Txn(ctx).
			If(clientv3.Compare(clientv3.ModRevision(testLegacyKey), "=", entry.GetModRevision())).
			Then(clientv3.OpDelete(testLegacyKey)).
			Else(clientv3.OpGet(testLegacyKey)).
			Commit()
		require.NoError(t, err)

		return resp
	}

	first := deleteAt()
	require.True(t, first.Succeeded)
	assert.False(t, alreadyDeleted(first, entry.GetModRevision()), "a genuine delete must not look like a missing key")
	assert.True(t, alreadyDeleted(deleteAt(), entry.GetModRevision()), "the already deleted key must be detected")
}

func TestMigrationLockSerializesHolders(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)
	settings := fastLockSettings(migrationLockTTLSeconds)

	first, err := acquireMigrationLock(ctx, client, settings)
	require.NoError(t, err)

	waitCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	_, err = acquireMigrationLock(waitCtx, client, settings)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a second holder must wait")

	require.NoError(t, first.release(ctx))

	second, err := acquireMigrationLock(ctx, client, settings)
	require.NoError(t, err, "the lock must be free once released")
	require.NoError(t, second.release(ctx))
}

func TestMigrationLockOfCrashedHolderExpires(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)

	// A holder that never refreshes nor releases its lock, as if it crashed.
	_, err := acquireMigrationLock(ctx, client, fastLockSettings(1))
	require.NoError(t, err)

	waitCtx, cancel := context.WithTimeout(ctx, testEventually)
	defer cancel()

	next, err := acquireMigrationLock(waitCtx, client, fastLockSettings(migrationLockTTLSeconds))
	require.NoError(t, err, "a crashed holder's lock must expire")
	require.NoError(t, next.release(ctx))
}

// TestWithMigrationLockStopsWhenLockIsLost: once another replica takes over
// the lock - here after it expired - the former holder's work is canceled.
func TestWithMigrationLockStopsWhenLockIsLost(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)

	result := make(chan error, 1)
	working := make(chan struct{})

	go func() {
		result <- withMigrationLock(ctx, client, fastLockSettings(migrationLockTTLSeconds),
			func(lockCtx context.Context) error {
				close(working)
				<-lockCtx.Done()

				return lockCtx.Err()
			})
	}()

	<-working

	// Expire the lock the way Kine's TTL would, then let another replica take it.
	remove(ctx, t, client, get(ctx, t, client, migrationLockKey))

	usurper, err := acquireMigrationLock(ctx, client, fastLockSettings(migrationLockTTLSeconds))
	require.NoError(t, err)

	select {
	case err := <-result:
		require.ErrorIs(t, err, ErrMigrationLockLost)
	case <-time.After(testEventually):
		require.Fail(t, "the holder that lost the lock kept running")
	}

	require.NoError(t, usurper.release(ctx))
}

// TestMigrationLockExpiresDuringStalledRefresh: a refresh that never returns
// must not keep the holder's work running once the lock may have expired.
func TestMigrationLockExpiresDuringStalledRefresh(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)

	lock, err := acquireMigrationLock(ctx, client, fastLockSettings(1))
	require.NoError(t, err)

	unblock := make(chan struct{})

	t.Cleanup(func() { close(unblock) })

	lock.store = stalledKV{KV: client.KV, unblock: unblock}

	lockCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	go lock.keepAlive(lockCtx, cancel)

	select {
	case <-lockCtx.Done():
		require.ErrorIs(t, context.Cause(lockCtx), ErrMigrationLockLost)
	case <-time.After(testEventually):
		require.Fail(t, "a stalled refresh kept the lock's holder running")
	}
}

// stalledKV's transactions don't return until unblock is closed, whatever
// their context says, like a request stuck on an unresponsive connection.
type stalledKV struct {
	clientv3.KV

	unblock <-chan struct{}
}

func (s stalledKV) Txn(context.Context) clientv3.Txn {
	return stalledTxn{unblock: s.unblock}
}

type stalledTxn struct {
	unblock <-chan struct{}
}

func (t stalledTxn) If(...clientv3.Cmp) clientv3.Txn { return t }

func (t stalledTxn) Then(...clientv3.Op) clientv3.Txn { return t }

func (t stalledTxn) Else(...clientv3.Op) clientv3.Txn { return t }

func (t stalledTxn) Commit() (*clientv3.TxnResponse, error) {
	<-t.unblock

	return nil, context.Canceled
}

func TestConcurrentMigrationsAgree(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)

	const objects = 20

	for i := range objects {
		create(ctx, t, client, testResourcePrefix+"cm-"+strconv.Itoa(i),
			`{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"cm-`+strconv.Itoa(i)+`","namespace":"team-a"}}`)
	}

	cfg := &config.KommodityConfig{KineURI: client.Endpoints()[0]}

	var waitGroup sync.WaitGroup

	errs := make([]error, 2)

	for replica := range errs {
		waitGroup.Go(func() {
			errs[replica] = migrateNamespacedKeysWithLock(ctx, cfg, fastLockSettings(migrationLockTTLSeconds))
		})
	}

	waitGroup.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}

	for i := range objects {
		assert.Nil(t, get(ctx, t, client, testResourcePrefix+"cm-"+strconv.Itoa(i)))
		assert.NotNil(t, get(ctx, t, client, testResourcePrefix+"team-a/cm-"+strconv.Itoa(i)))
	}

	assert.Nil(t, get(ctx, t, client, migrationLockKey), "the lock must be released")
}

// An older replica that is still running sees migrated objects as deleted and
// writes replacements under old-layout keys. Moving those later would
// overwrite the objects the new replicas have kept using since.
func TestMigrationRunsOnlyOnce(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := startTestKine(ctx, t)
	cfg := &config.KommodityConfig{KineURI: client.Endpoints()[0]}

	create(ctx, t, client, testLegacyKey, testObject("1"))
	require.NoError(t, migrateNamespacedKeysWithLock(ctx, cfg, fastLockSettings(migrationLockTTLSeconds)))
	assert.NotNil(t, get(ctx, t, client, migrationDoneKey))

	create(ctx, t, client, testLegacyKey, testObject("regenerated"))
	require.NoError(t, migrateNamespacedKeysWithLock(ctx, cfg, fastLockSettings(migrationLockTTLSeconds)))

	assert.Equal(t, testObject("1"), string(get(ctx, t, client, testNewKey).GetValue()))
	assert.Equal(t, testObject("regenerated"), string(get(ctx, t, client, testLegacyKey).GetValue()))
}

func startTestKine(ctx context.Context, t *testing.T) *clientv3.Client {
	t.Helper()

	handle, err := storage.Resolve(ctx, "sqlite://"+filepath.Join(t.TempDir(), "kine.db"))
	require.NoError(t, err)
	t.Cleanup(handle.Close)

	client, err := clientv3.New(clientv3.Config{
		Endpoints:   handle.Endpoints(),
		DialOptions: []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.Close()
	})

	return client
}

func create(ctx context.Context, t *testing.T, client *clientv3.Client, key string, value string) {
	t.Helper()

	resp, err := client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", 0)).
		Then(clientv3.OpPut(key, value)).
		Commit()
	require.NoError(t, err)
	require.True(t, resp.Succeeded, "seeding %s", key)
}

func update(ctx context.Context, t *testing.T, client *clientv3.Client, entry *mvccpb.KeyValue, value string) {
	t.Helper()

	key := string(entry.GetKey())

	resp, err := client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", entry.GetModRevision())).
		Then(clientv3.OpPut(key, value)).
		Else(clientv3.OpGet(key)).
		Commit()
	require.NoError(t, err)
	require.True(t, resp.Succeeded, "updating %s", key)
}

func remove(ctx context.Context, t *testing.T, client *clientv3.Client, entry *mvccpb.KeyValue) {
	t.Helper()

	key := string(entry.GetKey())

	resp, err := client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", entry.GetModRevision())).
		Then(clientv3.OpDelete(key)).
		Else(clientv3.OpGet(key)).
		Commit()
	require.NoError(t, err)
	require.True(t, resp.Succeeded, "deleting %s", key)
}

func get(ctx context.Context, t *testing.T, client *clientv3.Client, key string) *mvccpb.KeyValue {
	t.Helper()

	resp, err := client.Get(ctx, key)
	require.NoError(t, err)

	if len(resp.Kvs) == 0 {
		return nil
	}

	return resp.Kvs[0]
}
