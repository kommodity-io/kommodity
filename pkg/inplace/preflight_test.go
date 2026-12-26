package inplace_test

import (
	"testing"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallerPreflight(t *testing.T) {
	t.Parallel()

	registry := newTestRegistry(t)
	inspector := newInspector(inplace.InspectorOptions{})
	hcloud, digest := registry.push(t, "hcloud-installer/"+testSchematic,
		installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))
	metal, _ := registry.push(t, "metal", installerImage(t, amd64Kernel, installerUKI(t, metalCmdline)))

	request := inplace.PreflightRequest{
		InfrastructureKind: kindHCloudMachine,
		Architecture:       amd64,
		InstallerImage:     hcloud,
		TargetTalos:        testTalos,
		Schematic:          inplace.RunningSchematic{ID: testSchematic},
	}

	_, err := inspector.Preflight(t.Context(), request)
	require.ErrorIs(t, err, inplace.ErrInstallerPending)

	_, err = inspect(t, inspector, hcloud, amd64)
	require.NoError(t, err)

	result, err := inspector.Preflight(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, platformHCloud, result.Image.Platform)
	assert.Equal(t, hcloud+"@"+digest, result.PinnedReference)

	otherVersion := request
	otherVersion.TargetTalos = otherTalos
	_, err = inspector.Preflight(t.Context(), otherVersion)
	requireRefused(t, err, inplace.ErrInstallerReference, otherTalos, "v1.14.9")

	otherImage := request
	otherImage.Schematic.ID = otherSchematic
	_, err = inspector.Preflight(t.Context(), otherImage)
	requireRefused(t, err, inplace.ErrSchematicChange, testSchematic, otherSchematic)

	_, err = inspect(t, inspector, metal, amd64)
	require.NoError(t, err)

	wrongPlatform := request
	wrongPlatform.InstallerImage = metal
	wrongPlatform.Schematic = inplace.RunningSchematic{}
	_, err = inspector.Preflight(t.Context(), wrongPlatform)
	requireRefused(t, err, inplace.ErrPlatformMismatch, metal, `"metal"`, `"hcloud"`)

	byot := request
	byot.InfrastructureKind = kindByotMachine
	_, err = inspector.Preflight(t.Context(), byot)
	requireRefused(t, err, inplace.ErrUnsupportedInfrastructure, kindByotMachine, kindHCloudMachine)
}

// The tag does not decide which version a node boots, so the content must match with every form of reference.
func TestInstallerPreflightReadsVersionFromImage(t *testing.T) {
	t.Parallel()

	const customTag = testTalos + "-custom2"

	registry := newTestRegistry(t)
	inspector := newInspector(inplace.InspectorOptions{})
	right, digest := registry.pushTag(t, "right", customTag,
		installerImage(t, amd64Kernel, installerUKI(t, hcloudCmdline)))
	compiled, _ := registry.pushTag(t, "compiled", customTag,
		installerImage(t, amd64Kernel, versionedUKI(t, hcloudCmdline, customTag)))
	wrong, wrongDigest := registry.push(t, "wrong",
		installerImage(t, amd64Kernel, versionedUKI(t, hcloudCmdline, "v1.13.14")))

	preflight := func(image string) (inplace.PreflightResult, error) {
		_, err := inspect(t, inspector, image, amd64)
		require.NoError(t, err)

		return inspector.Preflight(t.Context(), inplace.PreflightRequest{
			InfrastructureKind: kindHCloudMachine, Architecture: amd64, InstallerImage: image, TargetTalos: testTalos,
		})
	}

	result, err := preflight(right)
	require.NoError(t, err)
	assert.Equal(t, right+"@"+digest, result.PinnedReference)

	_, err = preflight(compiled)
	require.NoError(t, err)

	for _, image := range []string{wrong, wrong + "@" + wrongDigest} {
		_, err = preflight(image)
		requireRefused(t, err, inplace.ErrInstallerVersion, image, "v1.13.14", testTalos)
	}
}

func TestCheckSchematic(t *testing.T) {
	t.Parallel()

	const selfBuilt = "registry.example.com/talos/installer-hcloud"

	extensions := []string{"kommodity-autobootstrap-extension"}

	for name, testCase := range map[string]struct {
		repository string
		running    inplace.RunningSchematic
		refused    bool
	}{
		"same schematic": {factoryImage, inplace.RunningSchematic{ID: testSchematic}, false},
		"same schematic with extensions": {
			factoryImage, inplace.RunningSchematic{ID: testSchematic, Extensions: extensions}, false,
		},
		"other schematic":                       {factoryImage, inplace.RunningSchematic{ID: otherSchematic}, true},
		"factory on plain node":                 {factoryImage, inplace.RunningSchematic{}, false},
		"factory on node with own extensions":   {factoryImage, inplace.RunningSchematic{Extensions: extensions}, true},
		"self-built on node with extensions":    {selfBuilt, inplace.RunningSchematic{Extensions: extensions}, false},
		"self-built on node with a schematic":   {selfBuilt, inplace.RunningSchematic{ID: testSchematic}, true},
		"self-built on a node without anything": {selfBuilt, inplace.RunningSchematic{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			installer := parse(t, testCase.repository+":"+testTalos)

			require.NoError(t, inplace.CheckSchematic(installer, testCase.running, true), "explicitly allowed")

			err := inplace.CheckSchematic(installer, testCase.running, false)
			if !testCase.refused {
				require.NoError(t, err)

				return
			}

			requireRefused(t, err, inplace.ErrSchematicChange, installer.String(), "talos.allowSchematicChange")
		})
	}
}

func TestCheckInstallerChange(t *testing.T) {
	t.Parallel()

	const (
		selfBuilt = "registry.example.com/talos/installer:" + testTalos
		mirror    = "mirror.example.com/hcloud-installer/"
	)

	//nolint:lll // One case per line reads better.
	for name, testCase := range map[string]struct {
		current, wanted, running, schematic string
		refused                             bool
	}{
		"same image":                      {current: selfBuilt, wanted: selfBuilt},
		"rebuilt with another suffix":     {current: selfBuilt + "-custom1", wanted: selfBuilt + "-custom2", refused: true},
		"suffix added":                    {current: selfBuilt, wanted: selfBuilt + "-custom2", refused: true},
		"another repository":              {current: selfBuilt, wanted: "example.com/installer:" + testTalos, refused: true},
		"same tag, digest added":          {current: selfBuilt, wanted: selfBuilt + "@" + testDigest},
		"same tag, digest changed":        {current: selfBuilt + "@sha256:" + testSchematic, wanted: selfBuilt + "@" + testDigest, refused: true},
		"another schematic":               {current: factoryImage + ":" + testTalos, wanted: mirror + otherSchematic + ":" + testTalos, refused: true},
		"another schematic the node runs": {current: factoryImage + ":" + testTalos, wanted: mirror + otherSchematic + ":" + testTalos, schematic: otherSchematic},
		"same schematic from a mirror":    {current: factoryImage + ":" + testTalos, wanted: mirror + testSchematic + ":" + testTalos},
		"factory to self-built":           {current: factoryImage + ":" + testTalos, wanted: selfBuilt, refused: true},
		"will be installed":               {current: selfBuilt + "-custom1", wanted: selfBuilt + "-custom2", running: otherTalos},
		"adopted, no installer before":    {wanted: selfBuilt + "-custom2"},
		"adopted, upgraded by hand":       {current: "registry.example.com/talos/installer:v1.14.8", wanted: selfBuilt + "-custom2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			running := testCase.running
			if running == "" {
				running = testTalos
			}

			err := inplace.CheckInstallerChange(testCase.current, parse(t, testCase.wanted), running,
				inplace.RunningSchematic{ID: testCase.schematic})
			if testCase.refused {
				requireRefused(t, err, inplace.ErrInstallerNotRun, testCase.current, testCase.wanted, testTalos)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
