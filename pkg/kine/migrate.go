package kine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
)

const (
	// registryPrefix is the storage prefix every pkg/storage resource lives under.
	registryPrefix = "/registry/"
	// maxKeyMigrationAttempts bounds how often moving one object is retried
	// while other writers keep changing it.
	maxKeyMigrationAttempts = 5
	// migrationDoneKey records that the migration completed once.
	migrationDoneKey = "/kommodity/migrations/namespaced-storage-keys"
)

// namespacedResources are the namespaced resources whose pkg/storage stores
// used to key objects as /registry/<resource>/<name>, ignoring the
// namespace, so same-named objects in different namespaces overwrote each
// other. They now use upstream's /registry/<resource>/<namespace>/<name>.
func namespacedResources() []string {
	return []string{
		"configmaps",
		"endpoints",
		"events",
		"rolebindings",
		"roles",
		"secrets",
		"serviceaccounts",
		"services",
	}
}

// MigrateNamespacedKeys moves every object stored under the old
// namespace-less key layout to its namespace-scoped key. It must run before
// the API server starts serving. Each object's namespace is read from the
// stored object itself.
//
// It runs once: replicas take turns through a lock shared in Kine, and the
// first to complete it records that, so later ones - and later restarts -
// skip it. No replica can therefore act on a snapshot taken before another
// one's migration. An interrupted run is resumed by the next one.
//
// Replicas of an older Kommodity must not run alongside it: they only read
// old-layout keys, so they see every migrated object as deleted, and they
// react to that - for example by regenerating the ServiceAccount signing key.
// Any old-layout writes made after the migration completed are therefore
// left alone rather than migrated. If an older replica writes while the
// migration runs, the most recent write wins when an old and a new copy of an
// object disagree - Kine revisions are global, so that is the same outcome as
// both writes going to one key. Objects that already collided under the old
// layout can't be recovered: only the one that survived is moved, to the
// namespace recorded in it.
func MigrateNamespacedKeys(ctx context.Context, cfg *config.KommodityConfig) error {
	return migrateNamespacedKeysWithLock(ctx, cfg, defaultLockSettings())
}

func migrateNamespacedKeysWithLock(ctx context.Context, cfg *config.KommodityConfig, settings lockSettings) error {
	client, err := clientv3.New(clientv3.Config{
		Endpoints:   []string{cfg.KineURI},
		DialTimeout: kineDialTimeout,
		DialOptions: []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
	})
	if err != nil {
		return fmt.Errorf("failed to create kine client for key migration: %w", err)
	}

	defer func() {
		_ = client.Close()
	}()

	return withMigrationLock(ctx, client, settings, func(lockCtx context.Context) error {
		return migrateNamespacedKeysOnce(lockCtx, client.KV)
	})
}

// migrateNamespacedKeysOnce migrates unless a previous run completed, and
// records completion. It must run under the migration lock.
func migrateNamespacedKeysOnce(ctx context.Context, store clientv3.KV) error {
	done, err := getKey(ctx, store, migrationDoneKey)
	if err != nil {
		return err
	}

	if done != nil {
		return nil
	}

	err = migrateNamespacedKeys(ctx, store)
	if err != nil {
		return err
	}

	_, err = store.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(migrationDoneKey), "=", 0)).
		Then(clientv3.OpPut(migrationDoneKey, time.Now().UTC().Format(time.RFC3339))).
		Commit()
	if err != nil {
		return fmt.Errorf("failed to record that the storage key migration completed: %w", err)
	}

	return nil
}

func migrateNamespacedKeys(ctx context.Context, store clientv3.KV) error {
	logger := logging.FromContext(ctx)

	for _, resource := range namespacedResources() {
		moved, err := migrateResourceKeys(ctx, store, resource)
		if err != nil {
			return fmt.Errorf("failed to migrate %s keys: %w", resource, err)
		}

		if moved > 0 {
			logger.Info("Migrated objects to namespace-scoped storage keys",
				zap.String("resource", resource), zap.Int("count", moved))
		}
	}

	return nil
}

// migrateResourceKeys moves every old-layout key of resource, returning how
// many objects it moved.
func migrateResourceKeys(ctx context.Context, store clientv3.KV, resource string) (int, error) {
	resourcePrefix := registryPrefix + resource + "/"

	resp, err := store.Get(ctx, resourcePrefix, clientv3.WithPrefix())
	if err != nil {
		return 0, fmt.Errorf("failed to list keys under %s: %w", resourcePrefix, err)
	}

	moved := 0

	for _, entry := range resp.Kvs {
		name := strings.TrimPrefix(string(entry.Key), resourcePrefix)
		if strings.Contains(name, "/") {
			// Already <namespace>/<name>.
			continue
		}

		didMove, err := migrateKey(ctx, store, resourcePrefix, entry)
		if err != nil {
			return moved, err
		}

		if didMove {
			moved++
		}
	}

	return moved, nil
}

// migrateKey moves one old-layout entry to its namespace-scoped key,
// reporting whether it did. If the old key changes while it is being moved,
// its latest version is moved instead.
func migrateKey(
	ctx context.Context,
	store clientv3.KV,
	resourcePrefix string,
	entry *mvccpb.KeyValue,
) (bool, error) {
	logger := logging.FromContext(ctx)
	name := strings.TrimPrefix(string(entry.Key), resourcePrefix)

	// ownCopy is the key and revision of a copy an earlier attempt made of a
	// version of the old key that has since changed.
	var ownCopy copyRef

	for range maxKeyMigrationAttempts {
		namespace, err := storedNamespace(entry.Value)
		if err != nil {
			logger.Warn("Leaving object under its old storage key: no namespace recorded in it",
				zap.String("key", string(entry.Key)), zap.Error(err))

			return false, undoCopy(ctx, store, ownCopy)
		}

		newKey := resourcePrefix + namespace + "/" + name

		if ownCopy.key != "" && ownCopy.key != newKey {
			// The old key now holds an object from another namespace, which
			// replaced the one copied earlier.
			err = undoCopy(ctx, store, ownCopy)
			if err != nil {
				return false, err
			}

			ownCopy = copyRef{}
		}

		changed, copied, err := moveKey(ctx, store, newKey, entry, ownCopy)
		if err != nil {
			return false, err
		}

		if changed == nil {
			return true, nil
		}

		entry, ownCopy = changed, copied
	}

	return false, fmt.Errorf("%w: %s", ErrKeyMigrationConflict, entry.Key)
}

// copyRef identifies a copy made at newKey: the revision it was written at.
type copyRef struct {
	key      string
	revision int64
}

// moveKey copies entry to newKey and deletes its old key. If the old key was
// changed meanwhile, it returns the old key's latest version to move instead,
// along with the copy just made, which that next attempt must not mistake for
// an independent, newer write. If the old key was deleted meanwhile, that
// deletion is the most recent write, so the copy is undone.
func moveKey(
	ctx context.Context,
	store clientv3.KV,
	newKey string,
	entry *mvccpb.KeyValue,
	ownCopy copyRef,
) (*mvccpb.KeyValue, copyRef, error) {
	oldKey := string(entry.Key)

	copyRevision, err := copyToNewKey(ctx, store, newKey, entry, ownCopy.revision)
	if err != nil {
		return nil, copyRef{}, err
	}

	copied := copyRef{key: newKey, revision: copyRevision}

	current, err := getKey(ctx, store, oldKey)
	if err != nil {
		return nil, copyRef{}, err
	}

	if current == nil {
		return nil, copyRef{}, undoCopy(ctx, store, copied)
	}

	if current.ModRevision != entry.ModRevision {
		return current, copied, nil
	}

	resp, err := store.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(oldKey), "=", entry.ModRevision)).
		Then(clientv3.OpDelete(oldKey)).
		Else(clientv3.OpGet(oldKey)).
		Commit()
	if err != nil {
		return nil, copyRef{}, fmt.Errorf("failed to delete %s: %w", oldKey, err)
	}

	if !resp.Succeeded {
		current = elseKV(resp)
		if current == nil {
			return nil, copyRef{}, undoCopy(ctx, store, copied)
		}

		return current, copied, nil
	}

	// Kine reports deleting an already deleted key as success; the deleted
	// row it returns then is the tombstone, not the version that was copied.
	if deletedOtherRevision(resp, entry.ModRevision) {
		return nil, copyRef{}, undoCopy(ctx, store, copied)
	}

	return nil, copyRef{}, nil
}

// copyTarget is one attempt's copy of entry to newKey. ownCopyRevision is the
// revision of a copy an earlier attempt made at newKey, which entry is newer
// than whatever that revision says.
type copyTarget struct {
	newKey          string
	entry           *mvccpb.KeyValue
	ownCopyRevision int64
	putOpts         []clientv3.OpOption
}

// copyToNewKey makes newKey hold entry's object, unless newKey holds a more
// recent write. It returns the revision newKey has if it now holds exactly
// entry's value, and 0 if it kept a more recent write.
func copyToNewKey(
	ctx context.Context,
	store clientv3.KV,
	newKey string,
	entry *mvccpb.KeyValue,
	ownCopyRevision int64,
) (int64, error) {
	target := copyTarget{newKey: newKey, entry: entry, ownCopyRevision: ownCopyRevision}
	if entry.Lease != 0 {
		// Events expire via a lease; keep them expiring.
		target.putOpts = []clientv3.OpOption{clientv3.WithLease(clientv3.LeaseID(entry.Lease))}
	}

	for range maxKeyMigrationAttempts {
		created, err := store.Txn(ctx).
			If(clientv3.Compare(clientv3.ModRevision(newKey), "=", 0)).
			Then(clientv3.OpPut(newKey, string(entry.Value), target.putOpts...)).
			Commit()
		if err != nil {
			return 0, fmt.Errorf("failed to create %s: %w", newKey, err)
		}

		if created.Succeeded {
			return created.Header.Revision, nil
		}

		// newKey already exists: an interrupted earlier run copied it, or
		// it was written through the new layout since.
		dest, err := getKey(ctx, store, newKey)
		if err != nil {
			return 0, err
		}

		if dest == nil {
			continue // Deleted in between; try creating it again.
		}

		revision, settled, err := reconcileExisting(ctx, store, target, dest)
		if err != nil {
			return 0, err
		}

		if settled {
			return revision, nil
		}
		// Changed again in between; reconcile with its latest version.
	}

	return 0, fmt.Errorf("%w: %s", ErrKeyMigrationConflict, newKey)
}

// reconcileExisting settles an already existing newKey (dest) with
// target.entry: the most recent write wins. It reports settled=false if newKey
// changed in between, so the caller has to look at it again.
func reconcileExisting(
	ctx context.Context,
	store clientv3.KV,
	target copyTarget,
	dest *mvccpb.KeyValue,
) (int64, bool, error) {
	logger := logging.FromContext(ctx)

	if bytes.Equal(dest.Value, target.entry.Value) {
		return dest.ModRevision, true, nil
	}

	ownCopy := dest.ModRevision == target.ownCopyRevision

	// Our own earlier copy is older than entry, whatever its revision says.
	if !ownCopy && dest.ModRevision > target.entry.ModRevision {
		logger.Warn("Keeping the newer namespace-scoped copy of a conflicting object",
			zap.String("key", target.newKey), zap.String("staleKey", string(target.entry.Key)))

		return 0, true, nil
	}

	updated, err := store.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(target.newKey), "=", dest.ModRevision)).
		Then(clientv3.OpPut(target.newKey, string(target.entry.Value), target.putOpts...)).
		Else(clientv3.OpGet(target.newKey)).
		Commit()
	if err != nil {
		return 0, false, fmt.Errorf("failed to update %s: %w", target.newKey, err)
	}

	if !updated.Succeeded {
		return 0, false, nil
	}

	if !ownCopy {
		logger.Warn("Replaced an older namespace-scoped copy of a conflicting object",
			zap.String("key", target.newKey), zap.String("newerKey", string(target.entry.Key)))
	}

	return updated.Header.Revision, true, nil
}

// undoCopy deletes a copy this migration made, unless something has written
// to it since.
func undoCopy(ctx context.Context, store clientv3.KV, copied copyRef) error {
	if copied.key == "" || copied.revision == 0 {
		return nil
	}

	_, err := store.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(copied.key), "=", copied.revision)).
		Then(clientv3.OpDelete(copied.key)).
		Else(clientv3.OpGet(copied.key)).
		Commit()
	if err != nil {
		return fmt.Errorf("failed to undo copy to %s: %w", copied.key, err)
	}

	return nil
}

// getKey returns key's current entry, or nil if it doesn't exist.
func getKey(ctx context.Context, store clientv3.KV, key string) (*mvccpb.KeyValue, error) {
	resp, err := store.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", key, err)
	}

	if len(resp.Kvs) == 0 {
		return nil, nil //nolint:nilnil // a missing key isn't an error here
	}

	return resp.Kvs[0], nil
}

// deletedOtherRevision reports whether a successful compare-and-delete in
// fact found the key already deleted: the row Kine reports as deleted is then
// a tombstone with its own revision. It reports false if Kine reports no row,
// so a copy is only ever undone on positive evidence.
func deletedOtherRevision(resp *clientv3.TxnResponse, revision int64) bool {
	for _, op := range resp.Responses {
		deleted := op.GetResponseDeleteRange()
		if deleted != nil && len(deleted.PrevKvs) > 0 {
			return deleted.PrevKvs[0].ModRevision != revision
		}
	}

	return false
}

// elseKV returns the key a failed compare-and-delete/update read back in its
// Else branch, or nil if the key no longer exists.
func elseKV(resp *clientv3.TxnResponse) *mvccpb.KeyValue {
	for _, op := range resp.Responses {
		rangeResp := op.GetResponseRange()
		if rangeResp != nil && len(rangeResp.Kvs) > 0 {
			return rangeResp.Kvs[0]
		}
	}

	return nil
}

// storedNamespace reads metadata.namespace from a JSON-encoded object, as
// pkg/storage's legacy codec writes it.
func storedNamespace(value []byte) (string, error) {
	object := metav1.PartialObjectMetadata{}

	err := json.Unmarshal(value, &object)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUndecodableStoredObject, err)
	}

	if object.Namespace == "" {
		return "", ErrStoredObjectWithoutNamespace
	}

	return object.Namespace, nil
}
