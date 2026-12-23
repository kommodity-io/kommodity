package inplace_test

import (
	"strings"
	"testing"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testTalos         = "v1.14.9"
	testSchematic     = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"
	otherSchematic    = "ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515"
	testDigest        = "sha256:451f510875d4e3207143cb7944677b6f460cd25534a277d425c42d620c0adadd"
	factoryImage      = "factory.talos.dev/hcloud-installer/" + testSchematic
	metalFactoryImage = "factory.talos.dev/metal-installer/" + testSchematic
)

func TestParseInstallerReference(t *testing.T) {
	t.Parallel()

	for image, want := range map[string]inplace.InstallerReference{
		factoryImage + ":v1.14.9": {Repository: factoryImage, Tag: testTalos, Schematic: testSchematic},
		factoryImage + ":v1.14.9@" + testDigest: {
			Repository: factoryImage, Tag: testTalos, Digest: testDigest, Schematic: testSchematic,
		},
		"factory.talos.dev/installer/" + testSchematic + ":v1.14.9": {
			Repository: "factory.talos.dev/installer/" + testSchematic, Tag: testTalos, Schematic: testSchematic,
		},
		"mirror.example.com:5000/talos/metal-installer/" + testSchematic + ":v1.14.9": {
			Repository: "mirror.example.com:5000/talos/metal-installer/" + testSchematic, Tag: testTalos,
			Schematic: testSchematic,
		},
		"registry.example.com/talos/installer-hcloud:v1.14.9": {
			Repository: "registry.example.com/talos/installer-hcloud", Tag: testTalos,
		},
		"registry.example.com/installer:v1.14.9-custom2": {
			Repository: "registry.example.com/installer", Tag: "v1.14.9-custom2",
		},
		"registry.example.com/installer:v1.14.9-custom2@" + testDigest: {
			Repository: "registry.example.com/installer", Tag: "v1.14.9-custom2", Digest: testDigest,
		},
	} {
		parsed, err := inplace.ParseInstallerReference(image, testTalos)
		require.NoError(t, err, image)
		assert.Equal(t, want, parsed, image)
		assert.Equal(t, image, parsed.String())
		assert.Equal(t, testTalos, parsed.TalosVersion())
	}
}

func TestParseInstallerReferencePrerelease(t *testing.T) {
	t.Parallel()

	const repository = "registry.example.com/installer"

	for tag, version := range map[string]string{
		"v1.15.0-alpha.1":        "v1.15.0-alpha.1",
		"v1.15.0-rc.0-custom2":   "v1.15.0-rc.0",
		"v1.15.0-custom2-rc.0":   "v1.15.0",
		"v1.15.0-20261201_a.b-c": "v1.15.0",
	} {
		parsed, err := inplace.ParseInstallerReference(repository+":"+tag, version)
		require.NoError(t, err, tag)
		assert.Equal(t, version, parsed.TalosVersion(), tag)
	}

	_, err := inplace.ParseInstallerReference(repository+":v1.15.0-rc.0", "v1.15.0")
	requireRefused(t, err, inplace.ErrInstallerReference, "v1.15.0-rc.0")
}

func TestParseInstallerReferenceRefuses(t *testing.T) {
	t.Parallel()

	const repository = "ghcr.io/example/installer"

	for name, image := range map[string]string{
		"empty":                     "",
		"not a reference":           "https://ghcr.io/example:v1.14.9",
		"no tag":                    repository,
		"registry port is no tag":   "localhost:5000/installer",
		"digest only":               repository + "@" + testDigest,
		"floating":                  repository + ":latest",
		"minor only":                repository + ":v1.14",
		"other patch":               repository + ":v1.14.8",
		"empty suffix":              repository + ":v1.14.9-",
		"suffix without separator":  repository + ":v1.14.9custom2",
		"suffix on other patch":     repository + ":v1.14.8-custom2",
		"prerelease":                repository + ":v1.14.9-rc.1",
		"suffixed prerelease":       repository + ":v1.14.9-beta.0-custom2",
		"no v prefix":               repository + ":1.14.9",
		"short digest":              repository + ":v1.14.9@sha256:abcd",
		"sha512":                    repository + ":v1.14.9@sha512:" + strings.Repeat("ab", 64),
		"factory without schematic": "factory.talos.dev/hcloud-installer:v1.14.9",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := inplace.ParseInstallerReference(image, testTalos)
			requireRefused(t, err, inplace.ErrInstallerReference, testTalos[:len("v1.14")])
		})
	}

	_, err := inplace.ParseInstallerReference(repository+":v1.14", "v1.14")
	requireRefused(t, err, inplace.ErrInvalidVersion)
}
