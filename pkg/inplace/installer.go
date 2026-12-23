package inplace

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"go.uber.org/zap"
	"k8s.io/utils/lru"
)

const (
	installerOS         = "linux"
	installerKernelPath = "usr/install/%s/vmlinuz.efi"

	// cacheSize bounds the number of references and of digests that are remembered.
	cacheSize = 128

	defaultMaxImageSize        int64 = 1 << 30
	defaultMaxUncompressedSize int64 = 4 << 30
	defaultRefreshInterval           = 10 * time.Minute
	defaultRetryInterval             = 30 * time.Second
	defaultInspectTimeout            = 10 * time.Minute
)

// InstallerImage is what an installer image says about itself.
type InstallerImage struct {
	// Digest is the digest the reference resolves to. For a multi-platform image it is the digest of the index.
	Digest string
	// Platform is the value of talos.platform on the kernel command line, such as hcloud or metal.
	Platform string
	// TalosVersion is the Talos version the image contains, such as v1.14.9. It is read from the kernel image and
	// does not depend on the tag.
	TalosVersion string
	// KernelArgs is the kernel command line the installer writes.
	KernelArgs []string
}

// InspectorOptions tunes an InstallerInspector. Zero values select the defaults.
type InspectorOptions struct {
	// MaxImageSize is the largest compressed image, summed over its layers, that is downloaded. Default 1 GiB.
	MaxImageSize int64
	// MaxUncompressedSize is the largest uncompressed layer that is read. Default 4 GiB.
	MaxUncompressedSize int64
	// RefreshInterval is how long a tag is trusted to point at the same digest. Default 10 minutes.
	RefreshInterval time.Duration
	// RetryInterval is the time between attempts after a failed download. Default 30 seconds.
	RetryInterval time.Duration
	// Timeout is the longest a single download may take. Default 10 minutes.
	Timeout time.Duration
}

// InstallerInspector reads the Talos version, platform and kernel arguments out of installer images. Downloads run in
// the background one at a time, are streamed instead of stored, and their results are cached by digest. It is safe for
// concurrent use, and one instance should be shared by all callers.
type InstallerInspector struct {
	keychain fileKeychain
	options  InspectorOptions
	download chan struct{}

	mutex   sync.Mutex
	entries *lru.Cache
	digests *lru.Cache
}

type inspectionKey struct {
	image        string
	architecture string
}

// inspection is the state of one reference. It is guarded by the inspector's mutex.
type inspection struct {
	running  bool
	finished time.Time
	image    *InstallerImage
	err      error
}

// inspectionResult is the cached outcome for a digest: an image, or a refusal of its content.
type inspectionResult struct {
	image *InstallerImage
	err   error
}

// NewInstallerInspector creates an inspector with the registry credentials from the configuration.
func NewInstallerInspector(cfg *config.InPlaceConfig, options InspectorOptions) *InstallerInspector {
	options.MaxImageSize = positiveOr(options.MaxImageSize, defaultMaxImageSize)
	options.MaxUncompressedSize = positiveOr(options.MaxUncompressedSize, defaultMaxUncompressedSize)
	options.RefreshInterval = positiveOr(options.RefreshInterval, defaultRefreshInterval)
	options.RetryInterval = positiveOr(options.RetryInterval, defaultRetryInterval)
	options.Timeout = positiveOr(options.Timeout, defaultInspectTimeout)

	return &InstallerInspector{
		keychain: fileKeychain{path: cfg.InstallerRegistryAuthFile},
		options:  options,
		download: make(chan struct{}, 1),
		entries:  lru.New(cacheSize),
		digests:  lru.New(cacheSize),
	}
}

func positiveOr[T int64 | time.Duration](value T, fallback T) T {
	if value > 0 {
		return value
	}

	return fallback
}

// Inspect returns what is known about an installer image and never blocks on the network. The first call for an image
// starts a background inspection and returns ErrInstallerPending. ErrInstallerUnavailable means the last attempt
// failed and is repeated by a later call. A *RefusedError means the image content cannot be used.
//
// A tag is resolved again after the refresh interval. The previous result is returned until that has finished, so
// callers must install by the returned digest.
func (i *InstallerInspector) Inspect(
	ctx context.Context,
	installer InstallerReference,
	architecture string,
) (InstallerImage, error) {
	if architecture != "amd64" && architecture != "arm64" {
		return InstallerImage{}, refuse(ErrUnsupportedArchitecture,
			"the node reports architecture %q: Talos installers exist for amd64 and arm64 only", architecture)
	}

	key := inspectionKey{image: installer.String(), architecture: architecture}

	i.mutex.Lock()
	defer i.mutex.Unlock()

	entry := i.entry(key)

	if !entry.running && i.stale(entry, installer) {
		entry.running = true

		// The inspection outlives the reconcile that asked for it.
		go i.run(context.WithoutCancel(ctx), entry, installer, architecture)
	}

	switch {
	case entry.image != nil:
		image := *entry.image
		image.KernelArgs = slices.Clone(image.KernelArgs)

		return image, nil
	case entry.err != nil:
		return InstallerImage{}, entry.err
	default:
		return InstallerImage{}, fmt.Errorf("%w: %s (%s)", ErrInstallerPending, installer, architecture)
	}
}

func (i *InstallerInspector) entry(key inspectionKey) *inspection {
	cached, found := i.entries.Get(key)
	if found {
		if entry, ok := cached.(*inspection); ok {
			return entry
		}
	}

	entry := &inspection{}
	i.entries.Add(key, entry)

	return entry
}

func (i *InstallerInspector) stale(entry *inspection, installer InstallerReference) bool {
	age := time.Since(entry.finished)

	switch {
	case entry.finished.IsZero():
		return true
	case errors.Is(entry.err, ErrInstallerUnavailable):
		return age >= i.options.RetryInterval
	case installer.Digest != "":
		return false
	default:
		return age >= i.options.RefreshInterval
	}
}

func (i *InstallerInspector) run(
	ctx context.Context,
	entry *inspection,
	installer InstallerReference,
	architecture string,
) {
	logger := logging.FromContext(ctx).With(
		zap.String("installer", installer.String()),
		zap.String("architecture", architecture))

	image, err := i.inspect(ctx, installer, architecture)
	if err != nil {
		logger.Warn("Failed to inspect installer image", zap.Error(err))
	} else {
		logger.Info("Inspected installer image",
			zap.String("digest", image.Digest),
			zap.String("platform", image.Platform),
			zap.String("talosVersion", image.TalosVersion))
	}

	i.mutex.Lock()
	defer i.mutex.Unlock()

	entry.running = false
	entry.finished = time.Now()
	entry.err = err

	// A registry outage does not invalidate an image that was read before.
	if !errors.Is(err, ErrInstallerUnavailable) {
		entry.image = image
	}
}

func (i *InstallerInspector) inspect(
	ctx context.Context,
	installer InstallerReference,
	architecture string,
) (*InstallerImage, error) {
	i.download <- struct{}{}

	defer func() { <-i.download }()

	ctx, cancel := context.WithTimeout(ctx, i.options.Timeout)
	defer cancel()

	image, digest, err := i.fetch(ctx, installer, architecture)
	if err != nil {
		return nil, unavailable(installer, err)
	}

	key := inspectionKey{image: digest, architecture: architecture}

	cached, found := i.digests.Get(key)
	if found {
		if result, ok := cached.(inspectionResult); ok {
			return result.image, result.err
		}
	}

	kernel, platform, err := i.readImage(image, architecture)

	_, transferFailed := errors.AsType[*downloadError](err)
	if transferFailed {
		return nil, unavailable(installer, err)
	}

	result := inspectionResult{image: &InstallerImage{
		Digest:       digest,
		Platform:     platform,
		TalosVersion: kernel.talosVersion,
		KernelArgs:   kernel.args,
	}}
	if err != nil {
		result = inspectionResult{err: refuse(ErrInstallerInvalid,
			"installer %s (%s, %s) cannot be used: %v. Use an installer built by the Talos imager or image factory",
			installer, digest, architecture, err)}
	}

	i.digests.Add(key, result)

	return result.image, result.err
}

func unavailable(installer InstallerReference, err error) error {
	return fmt.Errorf("%w: %s: %w. Kommodity retries; check that it can reach the registry and has pull access",
		ErrInstallerUnavailable, installer, err)
}

// fetch reads the manifests of an image and returns the image for the architecture with the digest of the reference.
func (i *InstallerInspector) fetch(
	ctx context.Context,
	installer InstallerReference,
	architecture string,
) (v1.Image, string, error) {
	target := installer.Repository + ":" + installer.Tag
	if installer.Digest != "" {
		target = installer.Repository + "@" + installer.Digest
	}

	parsed, err := name.ParseReference(target, name.StrictValidation)
	if err != nil {
		return nil, "", fmt.Errorf("failed to parse reference: %w", err)
	}

	descriptor, err := remote.Get(parsed,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(i.keychain),
		remote.WithPlatform(v1.Platform{OS: installerOS, Architecture: architecture}))
	if err != nil {
		return nil, "", fmt.Errorf("failed to read manifest: %w", err)
	}

	image, err := descriptor.Image()
	if err != nil {
		return nil, "", fmt.Errorf("failed to read the %s image: %w", architecture, err)
	}

	return image, descriptor.Digest.String(), nil
}

// readImage finds the kernel image in the topmost layer that has it.
func (i *InstallerInspector) readImage(image v1.Image, architecture string) (kernelImage, string, error) {
	layers, err := image.Layers()
	if err != nil {
		return kernelImage{}, "", fmt.Errorf("failed to list image layers: %w", err)
	}

	err = i.checkSize(layers)
	if err != nil {
		return kernelImage{}, "", err
	}

	file := fmt.Sprintf(installerKernelPath, architecture)

	for _, layer := range slices.Backward(layers) {
		kernel, found, err := scanLayer(layer, file, i.options.MaxUncompressedSize)
		if err != nil {
			return kernelImage{}, "", err
		}

		if !found {
			continue
		}

		platform, err := platformFromArgs(kernel.args)

		return kernel, platform, err
	}

	return kernelImage{}, "", errNoKernel
}

// checkSize compares the sizes in the manifest with the limit. The download cannot exceed them, because the registry
// client stops reading a layer at its declared size.
func (i *InstallerInspector) checkSize(layers []v1.Layer) error {
	remaining := i.options.MaxImageSize

	for _, layer := range layers {
		size, err := layer.Size()
		if err != nil {
			return fmt.Errorf("failed to read layer size: %w", err)
		}

		if size < 0 || size > remaining {
			return fmt.Errorf("%w: the image may have at most %d bytes compressed",
				errLayerTooLarge, i.options.MaxImageSize)
		}

		remaining -= size
	}

	return nil
}
