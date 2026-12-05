package kine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"

	"github.com/kommodity-io/kommodity/pkg/logging"
)

const (
	// migrationLockKey serializes storage key migrations across replicas.
	migrationLockKey = "/kommodity/locks/storage-key-migration"
	// migrationLockTTLSeconds is how long a crashed holder blocks others.
	migrationLockTTLSeconds = 30
	// migrationLockRenewInterval is how often the holder refreshes the lock.
	migrationLockRenewInterval = 10 * time.Second
	// migrationLockRetryInterval is how often a waiting replica retries.
	migrationLockRetryInterval = 2 * time.Second
)

// lockSettings are migrationLock's timings, overridable in tests.
type lockSettings struct {
	ttlSeconds    int64
	renewInterval time.Duration
	retryInterval time.Duration
}

func defaultLockSettings() lockSettings {
	return lockSettings{
		ttlSeconds:    migrationLockTTLSeconds,
		renewInterval: migrationLockRenewInterval,
		retryInterval: migrationLockRetryInterval,
	}
}

// migrationLock is a mutex shared through Kine by every replica. Kine
// supports neither lease keep-alives nor revocation, so the lock is a key
// written with a lease: each write restarts its TTL, which is how the holder
// keeps it, and a crashed holder's lock simply expires.
type migrationLock struct {
	store    clientv3.KV
	holder   string
	leaseID  clientv3.LeaseID
	revision int64
	settings lockSettings
}

// withMigrationLock runs work while holding the migration lock, waiting for
// another replica to release (or lose) it first. work's context is canceled if
// the lock can no longer be proven held, and the result is then
// ErrMigrationLockLost, so work never keeps going alongside another holder.
func withMigrationLock(
	ctx context.Context,
	client *clientv3.Client,
	settings lockSettings,
	work func(context.Context) error,
) error {
	lock, err := acquireMigrationLock(ctx, client, settings)
	if err != nil {
		return err
	}

	lockCtx, cancel := context.WithCancelCause(ctx)
	keepAliveDone := make(chan struct{})

	go func() {
		defer close(keepAliveDone)

		lock.keepAlive(lockCtx, cancel)
	}()

	workErr := work(lockCtx)

	lost := context.Cause(lockCtx)

	cancel(nil)
	<-keepAliveDone

	releaseErr := lock.release(context.WithoutCancel(ctx))

	if errors.Is(lost, ErrMigrationLockLost) {
		return fmt.Errorf("storage key migration stopped: %w", lost)
	}

	if workErr != nil {
		return workErr
	}

	return releaseErr
}

func acquireMigrationLock(ctx context.Context, client *clientv3.Client, settings lockSettings) (*migrationLock, error) {
	logger := logging.FromContext(ctx)

	lease, err := client.Grant(ctx, settings.ttlSeconds)
	if err != nil {
		return nil, fmt.Errorf("failed to grant migration lock lease: %w", err)
	}

	holder := uuid.NewString()

	for {
		resp, err := client.Txn(ctx).
			If(clientv3.Compare(clientv3.ModRevision(migrationLockKey), "=", 0)).
			Then(clientv3.OpPut(migrationLockKey, holder, clientv3.WithLease(lease.ID))).
			Commit()
		if err != nil {
			return nil, fmt.Errorf("failed to acquire migration lock: %w", err)
		}

		if resp.Succeeded {
			return &migrationLock{
				store:    client.KV,
				holder:   holder,
				leaseID:  lease.ID,
				revision: resp.Header.Revision,
				settings: settings,
			}, nil
		}

		logger.Info("Waiting for another replica's storage key migration")

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("stopped waiting for the migration lock: %w", ctx.Err())
		case <-time.After(settings.retryInterval):
		}
	}
}

// keepAlive refreshes the lock until ctx is done. It cancels ctx with
// ErrMigrationLockLost once another replica holds the lock, or once the lock
// hasn't been refreshed for a whole TTL and so may have expired.
func (l *migrationLock) keepAlive(ctx context.Context, cancel context.CancelCauseFunc) {
	logger := logging.FromContext(ctx)
	ttl := time.Duration(l.settings.ttlSeconds) * time.Second
	lastRenewed := time.Now()

	ticker := time.NewTicker(l.settings.renewInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		err := l.renew(ctx)
		if err == nil {
			lastRenewed = time.Now()

			continue
		}

		if errors.Is(err, ErrMigrationLockLost) || time.Since(lastRenewed) >= ttl {
			cancel(fmt.Errorf("%w: %w", ErrMigrationLockLost, err))

			return
		}

		logger.Warn("Failed to refresh the storage key migration lock, retrying", zap.Error(err))
	}
}

func (l *migrationLock) renew(ctx context.Context) error {
	resp, err := l.store.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(migrationLockKey), "=", l.revision)).
		Then(clientv3.OpPut(migrationLockKey, l.holder, clientv3.WithLease(l.leaseID))).
		Else(clientv3.OpGet(migrationLockKey)).
		Commit()
	if err != nil {
		return fmt.Errorf("failed to refresh migration lock: %w", err)
	}

	if !resp.Succeeded {
		return ErrMigrationLockLost
	}

	l.revision = resp.Header.Revision

	return nil
}

// release deletes the lock if this replica still holds it.
func (l *migrationLock) release(ctx context.Context) error {
	_, err := l.store.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(migrationLockKey), "=", l.revision)).
		Then(clientv3.OpDelete(migrationLockKey)).
		Else(clientv3.OpGet(migrationLockKey)).
		Commit()
	if err != nil {
		return fmt.Errorf("failed to release migration lock: %w", err)
	}

	return nil
}
