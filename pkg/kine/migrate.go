package kine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
)

// registryPrefix is the storage prefix every pkg/storage resource lives under.
const registryPrefix = "/registry/"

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
// It is idempotent and safe to interrupt or run from several replicas at
// once: each move creates the new key only if it doesn't exist yet, then
// deletes the old key only if it hasn't changed since it was read. Objects
// that already collided under the old layout can't be recovered - only the
// one that survived is moved, to the namespace recorded in it.
func MigrateNamespacedKeys(ctx context.Context, cfg *config.KommodityConfig) error {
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

	return migrateNamespacedKeys(ctx, client.KV)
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

		didMove, err := migrateKey(ctx, store, resourcePrefix, name, entry)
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
// reporting whether it moved it.
func migrateKey(
	ctx context.Context,
	store clientv3.KV,
	resourcePrefix string,
	name string,
	entry *mvccpb.KeyValue,
) (bool, error) {
	logger := logging.FromContext(ctx)
	oldKey := string(entry.Key)

	namespace, err := storedNamespace(entry.Value)
	if err != nil {
		logger.Warn("Leaving object under its old storage key: no namespace recorded in it",
			zap.String("key", oldKey), zap.Error(err))

		return false, nil
	}

	newKey := resourcePrefix + namespace + "/" + name

	putOpts := []clientv3.OpOption{}
	if entry.Lease != 0 {
		// Events expire via a lease; keep them expiring.
		putOpts = append(putOpts, clientv3.WithLease(clientv3.LeaseID(entry.Lease)))
	}

	// Create the new key only if it doesn't exist yet: an earlier,
	// interrupted run may already have created it.
	_, err = store.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(newKey), "=", 0)).
		Then(clientv3.OpPut(newKey, string(entry.Value), putOpts...)).
		Commit()
	if err != nil {
		return false, fmt.Errorf("failed to create %s: %w", newKey, err)
	}

	// Delete the old key only if nothing changed it since it was read.
	_, err = store.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(oldKey), "=", entry.ModRevision)).
		Then(clientv3.OpDelete(oldKey)).
		Else(clientv3.OpGet(oldKey)).
		Commit()
	if err != nil {
		return false, fmt.Errorf("failed to delete %s: %w", oldKey, err)
	}

	return true, nil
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
