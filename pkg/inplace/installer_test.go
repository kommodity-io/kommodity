package inplace_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	envPublicImages = "KOMMODITY_TEST_PUBLIC_INSTALLERS"
	amd64           = "amd64"
	arm64           = "arm64"
)

func isPending(err error) bool {
	return errors.Is(err, inplace.ErrInstallerPending)
}

func TestInstallerPlatform(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	inspector := newInspector(inplace.InspectorOptions{})

	for platform, cmdline := range map[string]string{platformHCloud: hcloudCmdline, platformMetal: metalCmdline} {
		image, digest := registry.push(t, platform, installerImage(t, amd64Kernel, installerUKI(t, cmdline)))

		_, err := inspector.Inspect(t.Context(), parse(t, image), amd64)
		require.ErrorIs(t, err, inplace.ErrInstallerPending)

		result, err := inspect(t, inspector, image, amd64)
		require.NoError(t, err)
		assert.Equal(t, platform, result.Platform)
		assert.Equal(t, strings.Fields(cmdline), result.KernelArgs)
		assert.Equal(t, testTalos, result.TalosVersion)
		assert.Equal(t, digest, result.Digest)
	}
}

func TestInstallerIndexSelectsArchitecture(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add:      installerImage(t, amd64Kernel, installerUKI(t, metalCmdline)),
			Platform: &v1.Platform{OS: "linux", Architecture: amd64},
		},
		mutate.IndexAddendum{
			Add:      installerImage(t, arm64Kernel, installerUKI(t, hcloudCmdline)),
			Platform: &v1.Platform{OS: "linux", Architecture: arm64},
		})
	image, digest := registry.push(t, "multi", index)
	inspector := newInspector(inplace.InspectorOptions{})

	for architecture, platform := range map[string]string{amd64: platformMetal, arm64: platformHCloud} {
		result, err := inspect(t, inspector, image, architecture)
		require.NoError(t, err)
		assert.Equal(t, platform, result.Platform)
		assert.Equal(t, digest, result.Digest, "the node must get the digest of the index")
	}

	_, err := inspector.Inspect(t.Context(), parse(t, image), "riscv64")
	requireRefused(t, err, inplace.ErrUnsupportedArchitecture, "riscv64")
}

func TestInstallerZstdLayer(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	layer := layerOf(t, map[string][]byte{amd64Kernel: installerUKI(t, hcloudCmdline)}, zstdLayer())
	image, _ := registry.push(t, "zstd", imageOf(t, layer))

	result, err := inspect(t, newInspector(inplace.InspectorOptions{}), image, amd64)
	require.NoError(t, err)
	assert.Equal(t, platformHCloud, result.Platform)
}

func TestInstallerRefusesContent(t *testing.T) {
	t.Parallel()

	const malformed = "not a valid PE file"

	uki := installerUKI(t, hcloudCmdline)

	for name, testCase := range map[string]struct {
		kernel  string
		uki     []byte
		message string
	}{
		"no cmdline": {
			amd64Kernel, ukiFile(t, peSection{name: osReleaseSection, content: osRelease(testTalos)}),
			"lacks a section: .cmdline",
		},
		"no os-release": {
			amd64Kernel, ukiFile(t, peSection{name: cmdlineSection, content: hcloudCmdline}), "lacks a section: .osrel",
		},
		"os-release without version": {
			amd64Kernel, ukiFile(t,
				peSection{name: cmdlineSection, content: hcloudCmdline},
				peSection{name: osReleaseSection, content: "ID=talos\n"}), "names no Talos version",
		},
		"os-release of something else": {amd64Kernel, versionedUKI(t, hcloudCmdline, "12"), "names no Talos version"},
		"truncated content":            {amd64Kernel, uki[:len(uki)/2], "truncated"},
		"truncated header":             {amd64Kernel, uki[:peSignatureOffset+10], malformed},
		"not a PE file":                {amd64Kernel, []byte(strings.Repeat("text", 100)), malformed},
		"empty file":                   {amd64Kernel, nil, malformed},
		"oversized cmdline":            {amd64Kernel, installerUKI(t, strings.Repeat("a", 65<<10)), "too large"},
		"no platform":                  {amd64Kernel, installerUKI(t, "console=tty0"), "exactly one talos.platform"},
		"two platforms": {
			amd64Kernel, installerUKI(t, hcloudCmdline+" "+metalCmdline), "exactly one talos.platform",
		},
		"another architecture": {arm64Kernel, uki, "no vmlinuz.efi for this architecture"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			registry := newTestRegistry(t)
			image, digest := registry.push(t, "installer", installerImage(t, testCase.kernel, testCase.uki))

			_, err := inspect(t, newInspector(inplace.InspectorOptions{}), image, amd64)
			requireRefused(t, err, inplace.ErrInstallerInvalid, testCase.message, image, digest)
		})
	}
}

func TestInstallerRefusesHugeLayers(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	image, _ := registry.push(t, "huge", installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))

	_, err := inspect(t, newInspector(inplace.InspectorOptions{MaxImageSize: 200}), image, amd64)
	requireRefused(t, err, inplace.ErrInstallerInvalid, "larger than allowed", "200 bytes compressed")
	assert.Zero(t, registry.downloads.Load(), "nothing may be downloaded")

	// The padding compresses well, so only the limit on the uncompressed size can stop it.
	bomb := layerOf(t, map[string][]byte{"padding": make([]byte, 1<<20)})
	image, _ = registry.push(t, "bomb", imageOf(t, bomb))

	_, err = inspect(t, newInspector(inplace.InspectorOptions{MaxUncompressedSize: 64 << 10}), image, amd64)
	requireRefused(t, err, inplace.ErrInstallerInvalid, "larger than allowed", "65536 bytes uncompressed")
}

func TestInstallerResultIsCachedByDigest(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	inspector := newInspector(inplace.InspectorOptions{RefreshInterval: time.Nanosecond})

	valid, digest := registry.push(t, "valid", installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))
	broken, _ := registry.push(t, "broken", installerImage(t, amd64Kernel, []byte("text")))

	_, err := inspect(t, inspector, valid, amd64)
	require.NoError(t, err)

	_, err = inspect(t, inspector, broken, amd64)
	require.ErrorIs(t, err, inplace.ErrInstallerInvalid)

	downloads := registry.downloads.Load()

	result, err := inspect(t, inspector, valid+"@"+digest, amd64)
	require.NoError(t, err)
	assert.Equal(t, digest, result.Digest)

	for range 20 {
		_, err = inspect(t, inspector, broken, amd64)
		require.ErrorIs(t, err, inplace.ErrInstallerInvalid)
		time.Sleep(poll)
	}

	assert.Equal(t, downloads, registry.downloads.Load(), "a known digest must not be downloaded again")
}

func TestInstallerMovedTagIsInspectedAgain(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	inspector := newInspector(inplace.InspectorOptions{RefreshInterval: time.Millisecond})

	image, first := registry.push(t, "moved", installerImage(t, amd64Kernel, installerUKI(t, metalCmdline)))
	result, err := inspect(t, inspector, image, amd64)
	require.NoError(t, err)
	assert.Equal(t, first, result.Digest)

	_, second := registry.push(t, "moved", installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))

	require.Eventually(t, func() bool {
		result, err = inspector.Inspect(t.Context(), parse(t, image), amd64)

		return err == nil && result.Digest == second && result.Platform == platformHCloud
	}, waitFor, poll)
}

func TestInstallerUnavailableIsRetried(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	image, _ := registry.push(t, "flaky", installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))
	inspector := newInspector(inplace.InspectorOptions{
		RetryInterval: time.Millisecond, RefreshInterval: time.Millisecond,
	})

	registry.setIntercept(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusForbidden)
	})

	_, err := inspect(t, inspector, image, amd64)
	require.ErrorIs(t, err, inplace.ErrInstallerUnavailable)
	require.NotErrorIs(t, err, inplace.ErrInstallerInvalid)
	assert.Contains(t, err.Error(), image)

	registry.setIntercept(nil)

	require.Eventually(t, func() bool {
		_, err = inspector.Inspect(t.Context(), parse(t, image), amd64)

		return err == nil
	}, waitFor, poll)

	// An outage after a successful inspection keeps the result.
	registry.setIntercept(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusForbidden)
	})

	for range 20 {
		_, err = inspector.Inspect(t.Context(), parse(t, image), amd64)
		require.NoError(t, err)
		time.Sleep(poll)
	}
}

func TestInstallerDamagedDownloadIsNotTrusted(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	good := installerImage(t, amd64Kernel, installerUKI(t, metalCmdline))
	image, _ := registry.push(t, "damaged", good)

	forged := layerOf(t, map[string][]byte{amd64Kernel: installerUKI(t, hcloudCmdline)})
	blob := &bytes.Buffer{}
	content, err := forged.Compressed()
	require.NoError(t, err)
	_, err = blob.ReadFrom(content)
	require.NoError(t, err)

	manifest, err := good.RawManifest()
	require.NoError(t, err)
	mediaType, err := good.MediaType()
	require.NoError(t, err)

	registry.setIntercept(func(writer http.ResponseWriter, request *http.Request) {
		if strings.Contains(request.URL.Path, "/manifests/") {
			writer.Header().Set("Content-Type", string(mediaType))
			_, _ = writer.Write(manifest)

			return
		}

		if strings.Contains(request.URL.Path, "/blobs/") {
			http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(blob.Bytes()))
		}
	})

	_, err = inspect(t, newInspector(inplace.InspectorOptions{}), image, amd64)
	require.ErrorIs(t, err, inplace.ErrInstallerUnavailable)
}

func TestInstallerRegistryCredentials(t *testing.T) {
	t.Parallel()

	const password = "s3cret-value"

	registry := newTestRegistry(t)
	image, _ := registry.push(t, "private", installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))
	backend := newProxy(t, registry)

	authFile := filepath.Join(t.TempDir(), "config.json")
	inspector := inplace.NewInstallerInspector(
		&config.InPlaceConfig{InstallerRegistryAuthFile: authFile},
		inplace.InspectorOptions{RetryInterval: time.Millisecond})
	private := strings.Replace(image, registry.host, backend.requireLogin("robot", password), 1)

	_, err := inspect(t, inspector, private, amd64)
	require.ErrorIs(t, err, inplace.ErrInstallerUnavailable)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, os.WriteFile(authFile, []byte(password), 0o600))
	require.Eventually(t, func() bool {
		_, err = inspector.Inspect(t.Context(), parse(t, private), amd64)

		return err != nil && strings.Contains(err.Error(), "not a valid Docker config.json")
	}, waitFor, poll)
	assert.NotContains(t, err.Error(), password)

	content, err := json.Marshal(map[string]any{
		"auths": map[string]any{backend.host: map[string]string{"username": "robot", "password": password}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(authFile, content, 0o600))

	// The file is read again, so a rotated Secret needs no restart.
	require.Eventually(t, func() bool {
		result, inspectErr := inspector.Inspect(t.Context(), parse(t, private), amd64)

		return inspectErr == nil && result.Platform == platformHCloud
	}, waitFor, poll)
}

func TestInstallerPublicImages(t *testing.T) {
	t.Parallel()

	if os.Getenv(envPublicImages) == "" {
		t.Skipf("set %s=1 to download about 250 MB from public registries", envPublicImages)
	}

	inspector := newInspector(inplace.InspectorOptions{})

	for _, testCase := range []struct{ image, talos, platform string }{
		{factoryImage + ":" + testTalos, testTalos, platformHCloud},
		{metalFactoryImage + ":v1.13.14", "v1.13.14", platformMetal},
	} {
		installer, err := inplace.ParseInstallerReference(testCase.image, testCase.talos)
		require.NoError(t, err)

		for _, architecture := range []string{amd64, arm64} {
			var result inplace.InstallerImage

			require.Eventually(t, func() bool {
				result, err = inspector.Inspect(t.Context(), installer, architecture)

				return !isPending(err)
			}, 5*time.Minute, time.Second)
			require.NoError(t, err)
			assert.Equal(t, testCase.platform, result.Platform)
			assert.Equal(t, testCase.talos, result.TalosVersion)
			t.Logf("%s %s: %s %v", testCase.image, architecture, result.Digest, result.KernelArgs)
		}
	}
}
