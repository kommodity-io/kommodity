// Package inplace holds the rules for upgrading Talos and Kubernetes on existing machines.
package inplace

import (
	"fmt"
	"strings"

	"github.com/blang/semver/v4"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/compatibility"
)

const versionPrefix = "v"

// Versions is a pair of Talos and Kubernetes versions, such as v1.14.9 and v1.35.3.
type Versions struct {
	Talos      string
	Kubernetes string
}

// VersionPlan tells which steps a node needs to reach the target versions.
type VersionPlan struct {
	// UpgradeTalos is false when the node already runs the target Talos version and needs no OS step.
	UpgradeTalos bool
	// UpgradeKubernetes is false when the node already runs the target Kubernetes version.
	UpgradeKubernetes bool
}

// CheckVersions decides whether a node may move from the versions it runs to the target versions.
// The current versions must come from the Node status, so that a node upgraded by hand is judged by what it runs.
// Every refusal is a *RefusedError.
func CheckVersions(current Versions, target Versions) (VersionPlan, error) {
	talos, err := parseVersionPair("Talos", current.Talos, target.Talos)
	if err != nil {
		return VersionPlan{}, err
	}

	kubernetes, err := parseVersionPair("Kubernetes", current.Kubernetes, target.Kubernetes)
	if err != nil {
		return VersionPlan{}, err
	}

	err = talos.checkStep(ErrTalosDowngrade, ErrTalosMinorSkip)
	if err != nil {
		return VersionPlan{}, err
	}

	err = kubernetes.checkStep(ErrKubernetesDowngrade, ErrKubernetesMinorSkip)
	if err != nil {
		return VersionPlan{}, err
	}

	plan := VersionPlan{UpgradeTalos: talos.changes(), UpgradeKubernetes: kubernetes.changes()}

	err = checkSupport(talos, kubernetes, plan)
	if err != nil {
		return VersionPlan{}, err
	}

	return plan, nil
}

type versionPair struct {
	component string
	current   semver.Version
	target    semver.Version
}

func parseVersionPair(component string, current string, target string) (versionPair, error) {
	currentVersion, err := parseVersion(current)
	if err != nil {
		return versionPair{}, refuse(ErrInvalidVersion,
			"the node reports %s version %q, which is not a full version such as v1.2.3", component, current)
	}

	targetVersion, err := parseVersion(target)
	if err != nil {
		return versionPair{}, refuse(ErrInvalidVersion,
			"target %s version %q is not a full version: set it in the form v1.2.3", component, target)
	}

	return versionPair{component: component, current: currentVersion, target: targetVersion}, nil
}

func parseVersion(version string) (semver.Version, error) {
	parsed, err := semver.Parse(strings.TrimPrefix(version, versionPrefix))
	if err != nil {
		return semver.Version{}, fmt.Errorf("failed to parse version %q: %w", version, err)
	}

	return parsed, nil
}

func (p versionPair) changes() bool {
	return !p.current.EQ(p.target)
}

func (p versionPair) checkStep(downgrade error, minorSkip error) error {
	if p.target.LT(p.current) {
		return refuse(downgrade,
			"%s cannot be downgraded in place from v%s to v%s: set the target to v%s or newer",
			p.component, p.current, p.target, p.current)
	}

	if p.target.Major != p.current.Major {
		return refuse(minorSkip,
			"%s cannot move from v%s to v%s in place: set the target to a v%d release",
			p.component, p.current, p.target, p.current.Major)
	}

	if p.target.Minor > p.current.Minor+1 {
		return refuse(minorSkip,
			"%s cannot move from v%s to v%s in one step: upgrade to a v%d.%d release first",
			p.component, p.current, p.target, p.current.Major, p.current.Minor+1)
	}

	return nil
}

func checkSupport(talos versionPair, kubernetes versionPair, plan VersionPlan) error {
	targetTalos, err := talosCompatibility(talos.target)
	if err != nil {
		return err
	}

	if plan.UpgradeTalos {
		err = checkTalosStep(targetTalos, talos, kubernetes)
		if err != nil {
			return err
		}
	}

	if !plan.UpgradeTalos && !plan.UpgradeKubernetes {
		return nil
	}

	err = kubernetesSupported(kubernetes.target, targetTalos)
	if err != nil {
		return refuse(ErrKubernetesUnsupported,
			"target Kubernetes v%s is not supported by Talos v%s (%v): choose a Kubernetes version Talos v%s supports",
			kubernetes.target, talos.target, err, talos.target)
	}

	return nil
}

// checkTalosStep checks the OS step, after which the node runs the target Talos with the current Kubernetes.
func checkTalosStep(targetTalos *compatibility.TalosVersion, talos versionPair, kubernetes versionPair) error {
	currentTalos, err := talosCompatibility(talos.current)
	if err != nil {
		return err
	}

	err = targetTalos.UpgradeableFrom(currentTalos)
	if err != nil {
		return refuse(ErrTalosUpgradePath,
			"Talos v%s cannot be upgraded to v%s (%v): "+
				"choose another Talos version, or update kommodity if it is older than Talos v%s",
			talos.current, talos.target, err, talos.target)
	}

	err = kubernetesSupported(kubernetes.current, targetTalos)
	if err != nil {
		return refuse(ErrKubernetesUnsupported,
			"running Kubernetes v%s is not supported by target Talos v%s (%v): "+
				"move Kubernetes to a version that both Talos v%s and v%s support in a separate change first",
			kubernetes.current, talos.target, err, talos.current, talos.target)
	}

	return nil
}

func talosCompatibility(version semver.Version) (*compatibility.TalosVersion, error) {
	parsed, err := compatibility.ParseTalosVersion(&machine.VersionInfo{Tag: versionPrefix + version.String()})
	if err != nil {
		return nil, refuse(ErrInvalidVersion, "Talos version v%s cannot be read: %v", version, err)
	}

	return parsed, nil
}

func kubernetesSupported(version semver.Version, talos *compatibility.TalosVersion) error {
	parsed, err := compatibility.ParseKubernetesVersion(version.String())
	if err != nil {
		return fmt.Errorf("failed to parse Kubernetes version: %w", err)
	}

	err = parsed.SupportedWith(talos)
	if err != nil {
		return fmt.Errorf("incompatible versions: %w", err)
	}

	return nil
}
