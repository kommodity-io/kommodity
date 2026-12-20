package server

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/controller/reconciler"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/webhookcert"
	"go.uber.org/zap"
	"gopkg.in/square/go-jose.v2/jwt"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/kubernetes/pkg/serviceaccount"
)

const (
	// signingKeyWatchFilterLabel is the label the signing key reconciler filters on.
	signingKeyWatchFilterLabel = "cluster.x-k8s.io/watch-filter"
	// signingKeyCacheAgeMaxSeconds is how long callers may cache the public keys. The key can
	// change at runtime when the signing key Secret is regenerated, so callers must not cache.
	signingKeyCacheAgeMaxSeconds = 0
	// signingKeyProbeInterval bounds storage reads driven by untrusted tokens carrying
	// unknown key IDs to one per interval.
	signingKeyProbeInterval = 30 * time.Second
)

// signingKeyProvider serves the ServiceAccount signing key persisted in the
// kommodity-system/service-account-signing-key Secret.
//
// Every replica sharing the same storage reads the key from that Secret, so all of
// them sign and verify tokens with the same key. The provider follows the Secret
// through an informer-backed lister: when the signing key reconciler regenerates the
// key, every replica picks it up without a restart.
//
// Tokens are signed with the key read from storage at signing time, not from the lister.
// The TokensController never re-signs a populated token, so a token signed with a stale
// key (for example when an informer relist delivers a recreated token Secret before the
// regenerated signing key Secret) would stay invalid forever.
//
// The informer cache can miss the Secret's deletion and regeneration, so storage is cross-checked before it is trusted.
//
// The key is not available before the server listens (the loopback client is needed
// to load or create the Secret), so the provider starts empty and is primed by the
// ensure-signing-key PostStartHook. Until then it verifies no tokens; the hook gates
// readiness, so this window is never served to clients.
//
// It implements both serviceaccount.PublicKeysGetter and serviceaccount.TokenGenerator.
type signingKeyProvider struct {
	secrets     corev1listers.SecretLister
	liveSecrets corev1client.SecretsGetter

	current atomic.Pointer[loadedSigningKey]

	// resolveMu guards the memo of the last lister-reported key resolution.
	resolveMu     sync.Mutex
	lastListerPEM []byte
	lastResolved  *loadedSigningKey

	// probeMu coalesces storage probes triggered by unknown key IDs.
	probeMu      sync.Mutex
	lastProbePEM []byte
	lastProbeAt  time.Time

	ready     chan struct{}
	readyOnce sync.Once
}

// loadedSigningKey is a parsed signing key together with the verifier and signer built from it.
type loadedSigningKey struct {
	keyPEM         []byte
	keyID          string
	keysGetter     serviceaccount.PublicKeysGetter
	tokenGenerator serviceaccount.TokenGenerator
}

var (
	_ serviceaccount.PublicKeysGetter = (*signingKeyProvider)(nil)
	_ serviceaccount.TokenGenerator   = (*signingKeyProvider)(nil)
)

// newSigningKeyProvider creates a provider that verifies tokens with the signing key Secret
// as seen by the given lister, and signs tokens with the Secret read live through liveSecrets.
func newSigningKeyProvider(
	secrets corev1listers.SecretLister,
	liveSecrets corev1client.SecretsGetter,
) *signingKeyProvider {
	return &signingKeyProvider{
		secrets:     secrets,
		liveSecrets: liveSecrets,
		ready:       make(chan struct{}),
	}
}

func newLoadedSigningKey(keyPEM []byte) (*loadedSigningKey, error) {
	key, err := convertPEMToRSAKey(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("failed to parse signing key: %w", err)
	}

	keyID, err := signingKeyID(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to derive signing key ID: %w", err)
	}

	keysGetter, err := serviceaccount.StaticPublicKeysGetter([]any{&key.PublicKey})
	if err != nil {
		return nil, fmt.Errorf("failed to create static public keys getter: %w", err)
	}

	tokenGenerator, err := serviceaccount.JWTTokenGenerator(serviceaccount.LegacyIssuer, key)
	if err != nil {
		return nil, fmt.Errorf("failed to build token generator: %w", err)
	}

	return &loadedSigningKey{
		keyPEM:         keyPEM,
		keyID:          keyID,
		keysGetter:     keysGetter,
		tokenGenerator: tokenGenerator,
	}, nil
}

// signingKeyID matches the unexported serviceaccount.keyIDFromPublicKey.
func signingKeyID(publicKey *rsa.PublicKey) (string, error) {
	publicKeyDERBytes, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		return "", fmt.Errorf("failed to serialize public key to DER format: %w", err)
	}

	digest := sha256.Sum256(publicKeyDERBytes)

	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

// AddListener is a no-op: the key is re-read on every call to GetPublicKeys.
func (p *signingKeyProvider) AddListener(_ serviceaccount.Listener) {}

// GetCacheAgeMaxSeconds returns 0, since the signing key can change at runtime.
func (p *signingKeyProvider) GetCacheAgeMaxSeconds() int {
	return signingKeyCacheAgeMaxSeconds
}

// An unknown key ID is cross-checked against storage; the informer cache can miss a rotation.
func (p *signingKeyProvider) GetPublicKeys(ctx context.Context, keyIDHint string) []serviceaccount.PublicKey {
	loaded := p.load(ctx)
	if loaded == nil {
		return nil
	}

	if keyIDHint != "" && keyIDHint != loaded.keyID {
		loaded = p.resolveUnknownKeyID(ctx, loaded, keyIDHint)
		if loaded == nil {
			return nil
		}
	}

	return loaded.keysGetter.GetPublicKeys(ctx, keyIDHint)
}

// GenerateToken signs a token with the signing key currently persisted in storage.
// It fails while the signing key Secret is missing, so that no token is signed with a key
// that is being replaced; the TokensController populates the token on its next resync.
func (p *signingKeyProvider) GenerateToken(
	ctx context.Context,
	claims *jwt.Claims,
	privateClaims any,
) (string, error) {
	secret, err := p.liveSecrets.Secrets(config.KommodityNamespace).
		Get(ctx, signingKeySecretName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get signing key secret: %w", err)
	}

	keyPEM := secret.Data[reconciler.SigningKeyDataKey]
	if len(keyPEM) == 0 {
		return "", fmt.Errorf("%w: signing key secret exists but missing: %s",
			ErrDataMissingFromSecret, reconciler.SigningKeyDataKey)
	}

	loaded, err := p.refresh(keyPEM)
	if err != nil {
		return "", err
	}

	token, err := loaded.tokenGenerator.GenerateToken(ctx, claims, privateClaims)
	if err != nil {
		return "", fmt.Errorf("failed to generate token: %w", err)
	}

	return token, nil
}

// setKey makes key the current signing key and marks the provider as ready.
func (p *signingKeyProvider) setKey(key *rsa.PrivateKey) error {
	loaded, err := newLoadedSigningKey(convertRSAKeyToPEM(key))
	if err != nil {
		return err
	}

	p.current.Store(loaded)
	p.readyOnce.Do(func() { close(p.ready) })

	return nil
}

// waitForKey blocks until the provider holds a signing key or ctx is done.
func (p *signingKeyProvider) waitForKey(ctx context.Context) error {
	select {
	case <-p.ready:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for signing key: %w", ctx.Err())
	}
}

// resolveUnknownKeyID adopts the storage key for an unknown key ID, healing a cache that missed a rotation.
func (p *signingKeyProvider) resolveUnknownKeyID(
	ctx context.Context, loaded *loadedSigningKey, keyIDHint string,
) *loadedSigningKey {
	storagePEM := p.probeStorageKey(ctx)
	if len(storagePEM) == 0 || bytes.Equal(storagePEM, loaded.keyPEM) {
		return loaded
	}

	storage, err := p.refresh(storagePEM)
	if err != nil {
		logging.FromContext(ctx).Warn("Ignoring invalid signing key in storage, keeping the current key",
			zap.String("secret", signingKeySecretName),
			zap.String("namespace", config.KommodityNamespace),
			zap.Error(err))

		return loaded
	}

	logging.FromContext(ctx).Info("Token key ID is unknown to the current signing key, adopting the key from storage",
		zap.String("secret", signingKeySecretName),
		zap.String("namespace", config.KommodityNamespace),
		zap.String("keyIDHint", keyIDHint))

	return storage
}

// A change seen in the informer cache is confirmed against storage, so a stale cache cannot override a rotation.
func (p *signingKeyProvider) load(ctx context.Context) *loadedSigningKey {
	cached := p.current.Load()

	secret, err := p.secrets.Secrets(config.KommodityNamespace).Get(signingKeySecretName)
	if err != nil {
		return cached
	}

	keyPEM := secret.Data[reconciler.SigningKeyDataKey]
	if len(keyPEM) == 0 {
		return cached
	}

	if cached != nil && bytes.Equal(keyPEM, cached.keyPEM) {
		return cached
	}

	return p.resolveListerKey(ctx, keyPEM)
}

// resolveListerKey resolves a lister-reported key against storage, publishing the winner only
// after resolution, and memoizes the result until the lister view or the current key changes.
func (p *signingKeyProvider) resolveListerKey(ctx context.Context, listerPEM []byte) *loadedSigningKey {
	p.resolveMu.Lock()
	defer p.resolveMu.Unlock()

	cached := p.current.Load()
	if p.lastResolved != nil && cached == p.lastResolved && bytes.Equal(listerPEM, p.lastListerPEM) {
		return p.lastResolved
	}

	candidate, err := newLoadedSigningKey(listerPEM)
	if err != nil {
		logging.FromContext(ctx).Warn("Ignoring invalid signing key in secret, keeping the current key",
			zap.String("secret", signingKeySecretName),
			zap.String("namespace", config.KommodityNamespace),
			zap.Error(err))

		return cached
	}

	resolved := candidate
	if cached != nil {
		resolved = p.resolveInformerChange(ctx, cached, candidate)
	}

	p.lastListerPEM = listerPEM
	p.lastResolved = resolved

	if resolved != cached {
		p.current.CompareAndSwap(cached, resolved)
	}

	return resolved
}

// Storage wins over the informer cache, which can miss the Secret's deletion and regeneration.
func (p *signingKeyProvider) resolveInformerChange(
	ctx context.Context, cached, candidate *loadedSigningKey,
) *loadedSigningKey {
	storagePEM := p.storageKeyPEM(ctx)

	switch {
	case len(storagePEM) == 0 || bytes.Equal(storagePEM, candidate.keyPEM):
		return candidate
	case bytes.Equal(storagePEM, cached.keyPEM):
		return cached
	default:
		loaded, err := p.refresh(storagePEM)
		if err != nil {
			logging.FromContext(ctx).Warn("Ignoring invalid signing key in storage, keeping the current key",
				zap.String("secret", signingKeySecretName),
				zap.String("namespace", config.KommodityNamespace),
				zap.Error(err))

			return candidate
		}

		logging.FromContext(ctx).Info("Informer cache is stale for the signing key, adopting the key from storage",
			zap.String("secret", signingKeySecretName),
			zap.String("namespace", config.KommodityNamespace))

		return loaded
	}
}

// Returns nil when the Secret is missing or unreadable, so storage never overrides on its own.
func (p *signingKeyProvider) storageKeyPEM(ctx context.Context) []byte {
	secret, err := p.liveSecrets.Secrets(config.KommodityNamespace).
		Get(ctx, signingKeySecretName, metav1.GetOptions{})
	if err != nil {
		return nil
	}

	return secret.Data[reconciler.SigningKeyDataKey]
}

// probeStorageKey coalesces storage reads to one per interval, so untrusted tokens with
// arbitrary key IDs cannot drive unbounded Secret reads.
func (p *signingKeyProvider) probeStorageKey(ctx context.Context) []byte {
	p.probeMu.Lock()
	defer p.probeMu.Unlock()

	if time.Since(p.lastProbeAt) < signingKeyProbeInterval {
		return p.lastProbePEM
	}

	p.lastProbePEM = p.storageKeyPEM(ctx)
	p.lastProbeAt = time.Now()

	return p.lastProbePEM
}

// refresh returns the signing key for keyPEM, parsing it only if it differs from the current
// key, and makes it the current key.
func (p *signingKeyProvider) refresh(keyPEM []byte) (*loadedSigningKey, error) {
	cached := p.current.Load()
	if cached != nil && bytes.Equal(keyPEM, cached.keyPEM) {
		return cached, nil
	}

	loaded, err := newLoadedSigningKey(keyPEM)
	if err != nil {
		return nil, err
	}

	// Only replace the key we compared against, so a concurrent refresh is not overwritten.
	// The caller still uses the key it read either way.
	p.current.CompareAndSwap(cached, loaded)

	return loaded, nil
}

// getOrCreateSigningKey returns the ServiceAccount signing key persisted in the signing key
// Secret, creating the Secret with a newly generated key only if it doesn't exist.
//
// It never overwrites an existing key, so it is safe to call concurrently from replicas
// sharing the same storage: whoever creates the Secret first wins, and the others load its key.
func getOrCreateSigningKey(ctx context.Context, client corev1client.CoreV1Interface) (*rsa.PrivateKey, error) {
	secrets := client.Secrets(config.KommodityNamespace)

	secret, err := secrets.Get(ctx, signingKeySecretName, metav1.GetOptions{})
	if err == nil {
		return signingKeyFromSecret(secret)
	}

	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get signing key secret: %w", err)
	}

	key, err := generateRSAPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate signing key: %w", err)
	}

	_, err = secrets.Create(ctx, newSigningKeySecret(key), metav1.CreateOptions{})
	if err == nil {
		return key, nil
	}

	if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("failed to create signing key secret: %w", err)
	}

	// Another replica created the Secret between our Get and Create. Use its key, so all
	// replicas agree on a single key.
	secret, err = secrets.Get(ctx, signingKeySecretName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get signing key secret created concurrently: %w", err)
	}

	return signingKeyFromSecret(secret)
}

func signingKeyFromSecret(secret *corev1.Secret) (*rsa.PrivateKey, error) {
	keyPEM, ok := secret.Data[reconciler.SigningKeyDataKey]
	if !ok {
		return nil, fmt.Errorf("%w: signing key secret exists but missing: %s",
			ErrDataMissingFromSecret, reconciler.SigningKeyDataKey)
	}

	return convertPEMToRSAKey(keyPEM)
}

func newSigningKeySecret(key *rsa.PrivateKey) *corev1.Secret {
	return &corev1.Secret{
		Name:      signingKeySecretName,
		Namespace: config.KommodityNamespace,
		Labels: map[string]string{
			signingKeyWatchFilterLabel: reconciler.SigningKeyControllerName,
		},
		Data: map[string][]byte{
			reconciler.SigningKeyDataKey: convertRSAKeyToPEM(key),
		},
		Type: corev1.SecretTypeOpaque,
	}
}

// ensureSigningKey loads the persisted signing key, creating it if none exists, and primes
// the provider with it.
func ensureSigningKey(
	ctx context.Context,
	client corev1client.CoreV1Interface,
	provider *signingKeyProvider,
) error {
	err := webhookcert.EnsureKommodityNamespace(ctx, client)
	if err != nil {
		return fmt.Errorf("failed to ensure the kommodity namespace: %w", err)
	}

	key, err := getOrCreateSigningKey(ctx, client)
	if err != nil {
		return fmt.Errorf("failed to get or create signing key: %w", err)
	}

	err = provider.setKey(key)
	if err != nil {
		return fmt.Errorf("failed to load signing key: %w", err)
	}

	return nil
}
