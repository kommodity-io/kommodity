package inplace_test

import (
	"testing"

	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const talos113 = "v1.13.0"

type versionCase struct {
	name     string
	current  inplace.Versions
	target   inplace.Versions
	plan     inplace.VersionPlan
	refused  error
	messages []string
}

func versions(talos string, kubernetes string) inplace.Versions {
	return inplace.Versions{Talos: talos, Kubernetes: kubernetes}
}

func runVersionCases(t *testing.T, cases []versionCase) {
	t.Helper()

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			plan, err := inplace.CheckVersions(testCase.current, testCase.target)
			assert.Equal(t, testCase.plan, plan)

			if testCase.refused == nil {
				require.NoError(t, err)

				return
			}

			requireRefused(t, err, testCase.refused, testCase.messages...)
		})
	}
}

func requireRefused(t *testing.T, err error, reason error, messages ...string) {
	t.Helper()

	var refused *inplace.RefusedError

	require.ErrorAs(t, err, &refused)
	require.ErrorIs(t, err, reason)

	for _, message := range messages {
		assert.Contains(t, err.Error(), message)
	}
}

func TestCheckVersionsAllows(t *testing.T) {
	t.Parallel()

	both := inplace.VersionPlan{UpgradeTalos: true, UpgradeKubernetes: true}
	talosOnly := inplace.VersionPlan{UpgradeTalos: true}
	kubernetesOnly := inplace.VersionPlan{UpgradeKubernetes: true}

	runVersionCases(t, []versionCase{
		{
			name:    "talos patch",
			current: versions("v1.13.1", "v1.34.2"), target: versions("v1.13.10", "v1.34.2"),
			plan: talosOnly,
		},
		{
			name:    "talos minor",
			current: versions("v1.12.4", "v1.34.2"), target: versions("v1.13.10", "v1.34.2"),
			plan: talosOnly,
		},
		{
			name:    "kubernetes minor",
			current: versions("v1.13.1", "v1.34.2"), target: versions("v1.13.1", "v1.35.0"),
			plan: kubernetesOnly,
		},
		{
			name:    "both",
			current: versions("v1.12.4", "v1.34.2"), target: versions("v1.13.10", "v1.35.0"),
			plan: both,
		},
		{
			name:    "release candidate to release",
			current: versions("v1.13.0-rc.0", "v1.34.2"), target: versions(talos113, "v1.34.2"),
			plan: talosOnly,
		},
		{
			name:    "no v prefix",
			current: versions("1.13.1", "1.34.2"), target: versions("v1.13.1", "v1.34.2"),
		},
		{
			name:    "already on target",
			current: versions("v1.13.1", "v1.34.2"), target: versions("v1.13.1", "v1.34.2"),
		},
		{
			name:    "already on an unsupported pair",
			current: versions("v1.13.1", "v1.30.2"), target: versions("v1.13.1", "v1.30.2"),
		},
		{
			name:    "leaves an unsupported pair",
			current: versions("v1.13.1", "v1.30.2"), target: versions("v1.13.1", "v1.31.0"),
			plan: kubernetesOnly,
		},
	})
}

func TestCheckVersionsRefusesTalos(t *testing.T) {
	t.Parallel()

	runVersionCases(t, []versionCase{
		{
			name:    "talos skips a minor",
			current: versions("v1.11.0", "v1.33.0"), target: versions(talos113, "v1.33.0"),
			refused: inplace.ErrTalosMinorSkip, messages: []string{"v1.11.0", talos113, "v1.12 release first"},
		},
		{
			name:    "talos major",
			current: versions(talos113, "v1.33.0"), target: versions("v2.0.0", "v1.33.0"),
			refused: inplace.ErrTalosMinorSkip, messages: []string{talos113, "v2.0.0"},
		},
		{
			name:    "talos patch downgrade",
			current: versions("v1.13.9", "v1.34.0"), target: versions("v1.13.2", "v1.34.0"),
			refused: inplace.ErrTalosDowngrade, messages: []string{"v1.13.9", "v1.13.2"},
		},
	})
}

func TestCheckVersionsRefusesKubernetes(t *testing.T) {
	t.Parallel()

	runVersionCases(t, []versionCase{
		{
			name:    "kubernetes skips a minor",
			current: versions(talos113, "v1.34.0"), target: versions(talos113, "v1.36.0"),
			refused: inplace.ErrKubernetesMinorSkip, messages: []string{"v1.34.0", "v1.36.0", "v1.35 release first"},
		},
		{
			name:    "kubernetes patch downgrade",
			current: versions(talos113, "v1.34.5"), target: versions(talos113, "v1.34.1"),
			refused: inplace.ErrKubernetesDowngrade, messages: []string{"v1.34.5", "v1.34.1"},
		},
		{
			name:    "current kubernetes too old for target talos",
			current: versions("v1.12.0", "v1.30.0"), target: versions(talos113, "v1.31.0"),
			refused: inplace.ErrKubernetesUnsupported, messages: []string{"running Kubernetes v1.30.0", "v1.12.0", talos113},
		},
		{
			name:    "target kubernetes too new for talos",
			current: versions(talos113, "v1.36.0"), target: versions(talos113, "v1.37.0"),
			refused: inplace.ErrKubernetesUnsupported, messages: []string{"target Kubernetes v1.37.0", "Talos v1.13.0"},
		},
		{
			name:    "talos release unknown to this build",
			current: versions("v1.98.0", "v1.36.0"), target: versions("v1.99.0", "v1.36.0"),
			refused: inplace.ErrTalosUpgradePath, messages: []string{"v1.98.0", "v1.99.0", "update kommodity"},
		},
		{
			name:    "floating target",
			current: versions(talos113, "v1.34.0"), target: versions("v1.13", "v1.34.0"),
			refused: inplace.ErrInvalidVersion, messages: []string{"target Talos", `"v1.13"`},
		},
		{
			name:    "node reports nothing",
			current: versions(talos113, ""), target: versions(talos113, "v1.34.0"),
			refused: inplace.ErrInvalidVersion, messages: []string{"the node reports Kubernetes"},
		},
	})
}

// TestCheckVersionsTalos114 covers the rows of the PRD that need machinery v1.14.
func TestCheckVersionsTalos114(t *testing.T) {
	t.Parallel()

	runVersionCases(t, []versionCase{
		{
			name:    "both",
			current: versions("v1.13.14", "v1.34.2"), target: versions(testTalos, "v1.35.3"),
			plan: inplace.VersionPlan{UpgradeTalos: true, UpgradeKubernetes: true},
		},
		{
			name:    "newest kubernetes",
			current: versions("v1.14.2", "v1.36.0"), target: versions(testTalos, "v1.37.4"),
			plan: inplace.VersionPlan{UpgradeTalos: true, UpgradeKubernetes: true},
		},
		{
			name:    "current kubernetes too old",
			current: versions("v1.13.14", "v1.31.0"), target: versions(testTalos, "v1.32.0"),
			refused: inplace.ErrKubernetesUnsupported, messages: []string{"running Kubernetes v1.31.0", testTalos},
		},
		{
			name:    "target kubernetes too new",
			current: versions("v1.14.2", "v1.37.0"), target: versions(testTalos, "v1.38.0"),
			refused: inplace.ErrKubernetesUnsupported, messages: []string{"target Kubernetes v1.38.0", testTalos},
		},
		{
			name:    "downgrade",
			current: versions(testTalos, "v1.35.0"), target: versions("v1.14.2", "v1.35.0"),
			refused: inplace.ErrTalosDowngrade, messages: []string{testTalos, "v1.14.2"},
		},
	})
}
