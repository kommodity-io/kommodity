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
	// migrationLockSafetyMargin is how long before the lock could expire the
	// holder stops, leaving its last requests time to complete.
	migrationLockSafetyMargin = 5 * time.Second
	// migrationLockReleaseTimeout bounds releasing the lock, so an unreachable
	// Kine can't stop the migration from returning.
	migrationLockReleaseTimeout = 5 * time.Second
)

// lockSettings are migrationLock's timings, overridable in tests.
type lockSettings struct {
	ttlSeconds    int64
	renewInterval time.Duration
	retryInterval time.Duration
	safetyMargin  time.Duration
}

func defaultLockSettings() lockSettings {
	return lockSettings{
		ttlSeconds:    migrationLockTTLSeconds,
		renewInterval: migrationLockRenewInterval,
		retryInterval: migrationLockRetryInterval,
		safetyMargin:  migrationLockSafetyMargin,
	}
}

// validity is how long after a write was sent the lock is still held: Kine
// expires a leased key a TTL after it stored the write, which can't be
// earlier than when it was sent.
func (s lockSettings) validity() time.Duration {
	return time.Duration(s.ttlSeconds)*time.Second - s.safetyMargin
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
	// heldUntil is when the lock may expire, counted from when its last
	// successful write was sent.
	heldUntil time.Time
	settings  lockSettings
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

	releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), migrationLockReleaseTimeout)
	defer cancelRelease()

	releaseErr := lock.release(releaseCtx)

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
		sent := time.Now()

		resp, err := client.Txn(ctx).
			If(clientv3.Compare(clientv3.ModRevision(migrationLockKey), "=", 0)).
			Then(clientv3.OpPut(migrationLockKey, holder, clientv3.WithLease(lease.ID))).
			Commit()
		if err != nil {
			return nil, fmt.Errorf("failed to acquire migration lock: %w", err)
		}

		if resp.Succeeded {
			return &migrationLock{
				store:     client.KV,
				holder:    holder,
				leaseID:   lease.ID,
				revision:  resp.Header.GetRevision(),
				heldUntil: sent.Add(settings.validity()),
				settings:  settings,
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
// may have expired because no refresh succeeded in time. The latter happens
// on a timer, so a stalled refresh can't delay it.
func (l *migrationLock) keepAlive(ctx context.Context, cancel context.CancelCauseFunc) {
	logger := logging.FromContext(ctx)

	expiry := time.AfterFunc(time.Until(l.heldUntil), func() {
		cancel(fmt.Errorf("%w: not refreshed before it may have expired", ErrMigrationLockLost))
	})
	defer expiry.Stop()

	ticker := time.NewTicker(l.settings.renewInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		err := l.renew(ctx)
		if errors.Is(err, ErrMigrationLockLost) {
			cancel(err)

			return
		}

		if err != nil {
			logger.Warn("Failed to refresh the storage key migration lock, retrying", zap.Error(err))

			continue
		}

		if !expiry.Stop() {
			return // It expired while the refresh was in flight.
		}

		expiry.Reset(time.Until(l.heldUntil))
	}
}

// renew rewrites the lock to restart its TTL. The request can't outlast the
// lock: past heldUntil, a successful write no longer proves it was held.
func (l *migrationLock) renew(ctx context.Context) error {
	renewCtx, cancel := context.WithDeadline(ctx, l.heldUntil)
	defer cancel()

	sent := time.Now()

	resp, err := l.store.Txn(renewCtx).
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

	l.revision = resp.Header.GetRevision()
	l.heldUntil = sent.Add(l.settings.validity())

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
