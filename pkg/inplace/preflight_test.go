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
		InfrastructureKind: "HCloudMachine",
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
	otherVersion.TargetTalos = "v1.14.8"
	_, err = inspector.Preflight(t.Context(), otherVersion)
	requireRefused(t, err, inplace.ErrInstallerReference, "v1.14.8", "v1.14.9")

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
	byot.InfrastructureKind = "ByotMachine"
	_, err = inspector.Preflight(t.Context(), byot)
	requireRefused(t, err, inplace.ErrUnsupportedInfrastructure, "ByotMachine", "HCloudMachine")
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
