//nolint:testpackage // white-box tests exercise unexported signing key helpers
package server

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/controller/reconciler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kubernetes/pkg/serviceaccount"
)

const (
	testReplicaCount   = 2
	testSecretsWatch   = "secrets"
	testTokenNamespace = "kube-system"
	testTokenSAName    = "test-sa"
	testEventuallyWait = 10 * time.Second
	testEventuallyTick = 10 * time.Millisecond
)

// testReplica is one Kommodity replica: its own API client, informers, signing key provider
// and ServiceAccount token authenticator, all backed by storage shared with the other replicas.
type testReplica struct {
	fake          *fake.Clientset
	client        corev1client.CoreV1Interface
	provider      *signingKeyProvider
	authenticator authenticator.Token
}

// newTestReplica starts a replica on top of the shared object tracker, which plays the role of
// the Postgres-backed Kine that all replicas share.
func newTestReplica(t *testing.T, tracker k8stesting.ObjectTracker) *testReplica {
	t.Helper()

	clientset := &fake.Clientset{}
	clientset.AddReactor("*", "*", k8stesting.ObjectReaction(tracker))

	watchStarted := make(chan struct{})

	var watchStartedOnce sync.Once

	clientset.AddWatchReactor("*", func(action k8stesting.Action) (bool, watch.Interface, error) {
		watcher, err := tracker.Watch(action.GetResource(), action.GetNamespace())
		if err != nil {
			return false, nil, fmt.Errorf("failed to watch %s: %w", action.GetResource(), err)
		}

		if action.GetResource().Resource == testSecretsWatch {
			watchStartedOnce.Do(func() { close(watchStarted) })
		}

		return true, watcher, nil
	})

	factory := informers.NewSharedInformerFactory(clientset, 0)
	provider := newSigningKeyProvider(factory.Core().V1().Secrets().Lister(), clientset.CoreV1())

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())

	// The fake tracker does not replay events missed before the watch starts.
	select {
	case <-watchStarted:
	case <-time.After(testEventuallyWait):
		require.FailNow(t, "secrets watch did not start")
	}

	validator, err := serviceaccount.NewLegacyValidator(false, nil, nil)
	require.NoError(t, err)

	return &testReplica{
		fake:     clientset,
		client:   clientset.CoreV1(),
		provider: provider,
		authenticator: serviceaccount.JWTTokenAuthenticator(
			[]string{serviceaccount.LegacyIssuer}, provider, nil, validator),
	}
}

func newTestTracker() k8stesting.ObjectTracker {
	return k8stesting.NewObjectTracker(scheme.Scheme, scheme.Codecs.UniversalDecoder())
}

func issueTestToken(t *testing.T, replica *testReplica) string {
	t.Helper()

	serviceAccount := corev1.ServiceAccount{
		Name:      testTokenSAName,
		Namespace: testTokenNamespace,
		UID:       types.UID("test-sa-uid"),
	}
	secret := corev1.Secret{
		Name:      testTokenSAName + "-token",
		Namespace: testTokenNamespace,
	}

	claims, privateClaims := serviceaccount.LegacyClaims(serviceAccount, secret)

	token, err := replica.provider.GenerateToken(context.Background(), claims, privateClaims)
	require.NoError(t, err)

	return token
}

func authenticates(replica *testReplica, token string) bool {
	_, ok, err := replica.authenticator.AuthenticateToken(context.Background(), token)

	return err == nil && ok
}

func getSigningKeySecret(t *testing.T, client corev1client.CoreV1Interface) *corev1.Secret {
	t.Helper()

	secret, err := client.Secrets(config.KommodityNamespace).
		Get(context.Background(), signingKeySecretName, metav1.GetOptions{})
	require.NoError(t, err)

	return secret
}

// startReplicasConcurrently runs ensureSigningKey on all replicas at once. Every replica is held
// back right before creating the Secret until all of them got there, so each one has seen that
// no Secret exists yet and they all race to create it.
func startReplicasConcurrently(t *testing.T, replicas []*testReplica) {
	t.Helper()

	var barrier sync.WaitGroup

	barrier.Add(len(replicas))

	for _, replica := range replicas {
		var once sync.Once

		replica.fake.PrependReactor("create", testSecretsWatch,
			func(_ k8stesting.Action) (bool, runtime.Object, error) {
				once.Do(func() {
					barrier.Done()
					barrier.Wait()
				})

				return false, nil, nil
			})
	}

	errs := make(chan error, len(replicas))

	for _, replica := range replicas {
		go func() {
			errs <- ensureSigningKey(context.Background(), replica.client, replica.provider)
		}()
	}

	for range replicas {
		require.NoError(t, <-errs)
	}
}

// TestSigningKeySharedByReplicas reproduces two replicas sharing one storage backend and asserts
// they settle on a single signing key that survives restarts and follows a regeneration.
func TestSigningKeySharedByReplicas(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker()

	replicas := make([]*testReplica, testReplicaCount)
	for i := range replicas {
		replicas[i] = newTestReplica(t, tracker)
	}

	replicaA, replicaB := replicas[0], replicas[1]

	// Concurrent first start: exactly one key wins and every replica uses it.
	startReplicasConcurrently(t, replicas)

	persisted := getSigningKeySecret(t, replicaA.client)
	originalKeyPEM := persisted.Data[reconciler.SigningKeyDataKey]
	require.NotEmpty(t, originalKeyPEM)

	for _, replica := range replicas {
		loaded := replica.provider.load(context.Background())
		require.NotNil(t, loaded)
		assert.Equal(t, originalKeyPEM, loaded.keyPEM, "replica must use the persisted key")
	}

	tokenFromA := issueTestToken(t, replicaA)
	assert.True(t, authenticates(replicaB, tokenFromA), "token signed by A must authenticate on B")

	// A restart (or an extra replica) reuses the persisted key instead of replacing it.
	restartedA := newTestReplica(t, tracker)
	require.NoError(t, ensureSigningKey(context.Background(), restartedA.client, restartedA.provider))

	assert.Equal(t, originalKeyPEM, getSigningKeySecret(t, restartedA.client).Data[reconciler.SigningKeyDataKey],
		"starting a replica must not rewrite the signing key")
	assert.True(t, authenticates(restartedA, tokenFromA), "existing tokens must survive a restart")
	assert.True(t, authenticates(replicaB, issueTestToken(t, restartedA)))

	// Deleting the Secret makes the signing key reconciler regenerate the key on one replica.
	// Every replica must follow it, so the rotated tokens are valid everywhere.
	err := replicaA.client.Secrets(config.KommodityNamespace).
		Delete(context.Background(), signingKeySecretName, metav1.DeleteOptions{})
	require.NoError(t, err)

	_, err = getOrCreateSigningKey(context.Background(), replicaA.client)
	require.NoError(t, err)

	regeneratedKeyPEM := getSigningKeySecret(t, replicaA.client).Data[reconciler.SigningKeyDataKey]
	require.NotEqual(t, originalKeyPEM, regeneratedKeyPEM)

	for _, replica := range []*testReplica{replicaA, replicaB, restartedA} {
		require.Eventually(t, func() bool {
			return string(replica.provider.load(context.Background()).keyPEM) == string(regeneratedKeyPEM)
		}, testEventuallyWait, testEventuallyTick, "replica must pick up the regenerated key")
	}

	assert.False(t, authenticates(replicaB, tokenFromA), "tokens signed with the old key must be rejected")
	assert.True(t, authenticates(replicaA, issueTestToken(t, replicaB)))
}

// TestGetOrCreateSigningKeyLosesCreateRace asserts that a replica which saw no Secret, but lost
// the race to create it, adopts the winner's key instead of overwriting it.
func TestGetOrCreateSigningKeyLosesCreateRace(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker()
	winner := newTestReplica(t, tracker)
	loser := newTestReplica(t, tracker)

	winnerKey, err := getOrCreateSigningKey(context.Background(), winner.client)
	require.NoError(t, err)

	// The loser's first read happened before the winner created the Secret.
	var staleRead sync.Once

	loser.fake.PrependReactor("get", testSecretsWatch, func(_ k8stesting.Action) (bool, runtime.Object, error) {
		handled := false

		staleRead.Do(func() { handled = true })

		if !handled {
			return false, nil, nil
		}

		return true, nil, apierrors.NewNotFound(corev1.Resource(testSecretsWatch), signingKeySecretName)
	})

	loserKey, err := getOrCreateSigningKey(context.Background(), loser.client)
	require.NoError(t, err)

	assert.True(t, winnerKey.Equal(loserKey), "loser must adopt the winner's key")
	assert.Equal(t, convertRSAKeyToPEM(winnerKey),
		getSigningKeySecret(t, loser.client).Data[reconciler.SigningKeyDataKey])
}

// TestSigningKeyProviderNotPrimed asserts that the provider neither verifies nor signs tokens
// before a key is persisted.
func TestSigningKeyProviderNotPrimed(t *testing.T) {
	t.Parallel()

	replica := newTestReplica(t, newTestTracker())

	assert.Empty(t, replica.provider.GetPublicKeys(context.Background(), ""))

	_, err := replica.provider.GenerateToken(context.Background(), nil, nil)
	require.Error(t, err)
	assert.True(t, apierrors.IsNotFound(err), "signing must fail while no key is persisted")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.ErrorIs(t, replica.provider.waitForKey(ctx), context.Canceled)
}

// TestSigningKeyProviderSignsWithPersistedKey asserts that tokens are signed with the key in
// storage even when the informer still holds the replaced key, for example during a relist that
// delivers a recreated token Secret before the regenerated signing key Secret. The TokensController
// never re-signs a populated token, so signing with the stale key would leave it invalid forever.
func TestSigningKeyProviderSignsWithPersistedKey(t *testing.T) {
	t.Parallel()

	staleKey, err := generateRSAPrivateKey()
	require.NoError(t, err)

	persistedKey, err := generateRSAPrivateKey()
	require.NoError(t, err)

	staleIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, staleIndexer.Add(newSigningKeySecret(staleKey)))

	liveClient := fake.NewSimpleClientset(newSigningKeySecret(persistedKey))

	provider := newSigningKeyProvider(corev1listers.NewSecretLister(staleIndexer), liveClient.CoreV1())
	require.NoError(t, provider.setKey(staleKey))

	token := issueTestToken(t, &testReplica{provider: provider})

	persisted, err := newLoadedSigningKey(convertRSAKeyToPEM(persistedKey))
	require.NoError(t, err)

	validator, err := serviceaccount.NewLegacyValidator(false, nil, nil)
	require.NoError(t, err)

	verifier := serviceaccount.JWTTokenAuthenticator(
		[]string{serviceaccount.LegacyIssuer}, persisted.keysGetter, nil, validator)

	_, ok, err := verifier.AuthenticateToken(context.Background(), token)
	require.NoError(t, err)
	assert.True(t, ok, "token must be signed with the persisted key")
}

// Reproduces a replica whose cache and current key both hold the replaced key after a missed rotation.
func TestSigningKeyProviderAdoptsStorageKeyOnUnknownKeyID(t *testing.T) {
	t.Parallel()

	staleKey, err := generateRSAPrivateKey()
	require.NoError(t, err)

	rotatedKey, err := generateRSAPrivateKey()
	require.NoError(t, err)

	staleIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, staleIndexer.Add(newSigningKeySecret(staleKey)))

	liveClient := fake.NewSimpleClientset(newSigningKeySecret(rotatedKey))

	provider := newSigningKeyProvider(corev1listers.NewSecretLister(staleIndexer), liveClient.CoreV1())
	require.NoError(t, provider.setKey(staleKey))

	rotated, err := newLoadedSigningKey(convertRSAKeyToPEM(rotatedKey))
	require.NoError(t, err)

	serviceAccount := corev1.ServiceAccount{
		Name:      testTokenSAName,
		Namespace: testTokenNamespace,
		UID:       types.UID("test-sa-uid"),
	}
	secret := corev1.Secret{
		Name:      testTokenSAName + "-token",
		Namespace: testTokenNamespace,
	}
	claims, privateClaims := serviceaccount.LegacyClaims(serviceAccount, secret)

	token, err := rotated.tokenGenerator.GenerateToken(context.Background(), claims, privateClaims)
	require.NoError(t, err)

	validator, err := serviceaccount.NewLegacyValidator(false, nil, nil)
	require.NoError(t, err)

	authn := serviceaccount.JWTTokenAuthenticator(
		[]string{serviceaccount.LegacyIssuer}, provider, nil, validator)

	_, ok, err := authn.AuthenticateToken(context.Background(), token)
	require.NoError(t, err)
	assert.True(t, ok, "token signed with the regenerated key must authenticate once storage is consulted")

	loaded := provider.load(context.Background())
	require.NotNil(t, loaded)
	assert.Equal(t, rotated.keyPEM, loaded.keyPEM, "the adopted key must become the current key")
	assert.Equal(t, rotated.keyPEM, provider.current.Load().keyPEM,
		"the adopted key must be published to current, not only returned")
	assert.Equal(t, rotated.keyPEM, provider.load(context.Background()).keyPEM,
		"a second load must not revert to the stale informer key")
}

// A stale informer cache must not revert a rotation recorded in storage.
func TestSigningKeyProviderStaleCacheCannotRevertRotatedKey(t *testing.T) {
	t.Parallel()

	staleKey, err := generateRSAPrivateKey()
	require.NoError(t, err)

	rotatedKey, err := generateRSAPrivateKey()
	require.NoError(t, err)

	staleIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, staleIndexer.Add(newSigningKeySecret(staleKey)))

	liveClient := fake.NewSimpleClientset(newSigningKeySecret(rotatedKey))

	provider := newSigningKeyProvider(corev1listers.NewSecretLister(staleIndexer), liveClient.CoreV1())
	require.NoError(t, provider.setKey(rotatedKey))

	loaded := provider.load(context.Background())
	require.NotNil(t, loaded)
	assert.Equal(t, convertRSAKeyToPEM(rotatedKey), loaded.keyPEM,
		"load must keep the current key when the cache view is stale and storage confirms it")
	assert.Equal(t, convertRSAKeyToPEM(rotatedKey), provider.current.Load().keyPEM,
		"current must never be published with the stale informer key")
	assert.Equal(t, convertRSAKeyToPEM(rotatedKey), provider.load(context.Background()).keyPEM,
		"a second load must keep the rotated key")
}
