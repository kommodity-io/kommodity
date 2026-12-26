package inplace

import (
	"context"
	"strings"
)

const (
	infrastructureKindHCloud = "HCloudMachine"
	platformHCloud           = "hcloud"
)

// PreflightRequest describes one node and the installer it should be upgraded with.
type PreflightRequest struct {
	// InfrastructureKind is the kind of the infrastructure machine, such as HCloudMachine.
	InfrastructureKind string
	// Architecture is the CPU architecture from the Node status: amd64 or arm64.
	Architecture string
	// InstallerImage is the wanted installer reference.
	InstallerImage string
	// TargetTalos is the wanted Talos version.
	TargetTalos string
	// Schematic is what the node runs now.
	Schematic RunningSchematic
	// AllowSchematicChange accepts an installer with another schematic than the node runs.
	AllowSchematicChange bool
}

// RunningSchematic is the image customisation a node reports.
type RunningSchematic struct {
	// ID is the image factory schematic ID, empty when the node reports none.
	ID string
	// Extensions are the names of the installed system extensions, without the virtual extensions Talos adds itself
	// ("schematic" and "modules.dep").
	Extensions []string
}

// PreflightResult is the outcome of a preflight that passed.
type PreflightResult struct {
	// Image is the inspected installer.
	Image InstallerImage
	// PinnedReference is the reference to give to the node: repo:tag@sha256:<hex> with the digest that was inspected.
	PinnedReference string
}

// Preflight checks that an installer can be used on a node. It never blocks on the network.
// A *RefusedError means the user has to change something. ErrInstallerPending and ErrInstallerUnavailable mean the
// caller has to ask again later.
func (i *InstallerInspector) Preflight(ctx context.Context, request PreflightRequest) (PreflightResult, error) {
	platform, err := ExpectedPlatform(request.InfrastructureKind)
	if err != nil {
		return PreflightResult{}, err
	}

	installer, err := ParseInstallerReference(request.InstallerImage, request.TargetTalos)
	if err != nil {
		return PreflightResult{}, err
	}

	err = CheckSchematic(installer, request.Schematic, request.AllowSchematicChange)
	if err != nil {
		return PreflightResult{}, err
	}

	image, err := i.Inspect(ctx, installer, request.Architecture)
	if err != nil {
		return PreflightResult{}, err
	}

	// The tag is only a name. What the image contains decides which version the node boots.
	if image.TalosVersion != installer.TalosVersion() {
		return PreflightResult{}, refuse(ErrInstallerVersion,
			"installer %s contains Talos %s but the target Talos version is %s: use an installer built for %s",
			installer, image.TalosVersion, installer.TalosVersion(), installer.TalosVersion())
	}

	// The installer replaces the kernel command line with its own, whether the server boots with GRUB or systemd-boot. A
	// node with another platform comes back without its hostname and provider ID.
	if image.Platform != platform {
		return PreflightResult{}, refuse(ErrPlatformMismatch,
			"installer %s is built for platform %q but %s nodes need %q: use an installer built for %s",
			installer, image.Platform, request.InfrastructureKind, platform, platform)
	}

	return PreflightResult{Image: image, PinnedReference: installer.WithDigest(image.Digest).String()}, nil
}

// ExpectedPlatform returns the Talos platform for an infrastructure machine kind and refuses unsupported kinds.
func ExpectedPlatform(infrastructureKind string) (string, error) {
	if infrastructureKind != infrastructureKindHCloud {
		return "", refuse(ErrUnsupportedInfrastructure,
			"in-place upgrades are not supported for infrastructure kind %q: only %s is supported, "+
				"use the Replace upgrade strategy for this pool",
			infrastructureKind, infrastructureKindHCloud)
	}

	return platformHCloud, nil
}

// CheckSchematic refuses an installer that would change the schematic or drop the extensions of a node, unless
// allowChange is set.
func CheckSchematic(installer InstallerReference, running RunningSchematic, allowChange bool) error {
	if allowChange || installer.Schematic == running.ID {
		return nil
	}

	const remedy = "set talos.allowSchematicChange to true to accept the change"

	if running.ID == "" {
		if len(running.Extensions) == 0 {
			return nil
		}

		return refuse(ErrSchematicChange,
			"installer %s comes from an image factory, but the node has extensions (%s) and no schematic: "+
				"use an installer with the same extensions, or %s",
			installer, strings.Join(running.Extensions, ", "), remedy)
	}

	if installer.Schematic == "" {
		return refuse(ErrSchematicChange,
			"installer %s has no schematic but the node runs schematic %s: use a factory installer with that schematic, or %s",
			installer, running.ID, remedy)
	}

	return refuse(ErrSchematicChange,
		"installer %s has schematic %s but the node runs schematic %s: use the same schematic, or %s",
		installer, installer.Schematic, running.ID, remedy)
}

// CheckInstallerChange refuses an installer that differs from the one in the current configuration of a node while the
// node already runs its Talos version. An installer only runs when the Talos version changes, so the update would be
// reported as done with nothing installed.
//
// It allows what cannot be told apart from adopting a node: a current configuration that names no installer, or one of
// another Talos version than the node runs. It also allows an installer whose schematic the node reports.
func CheckInstallerChange(
	currentImage string,
	wanted InstallerReference,
	runningTalos string,
	running RunningSchematic,
) error {
	if runningTalos != wanted.TalosVersion() {
		return nil
	}

	current, err := ParseInstallerReference(currentImage, runningTalos)
	if err != nil || sameInstaller(current, wanted) || wanted.Schematic != "" && wanted.Schematic == running.ID {
		return nil //nolint:nilerr // A current image that names no version says nothing about what the node runs.
	}

	return refuse(ErrInstallerNotRun,
		"installer %s differs from %s, but the node already runs Talos %s and an installer only runs when the Talos "+
			"version changes: go back to %s until the next Talos version, or replace the machine",
		wanted, current, runningTalos, current)
}

// sameInstaller reports whether two references to the same Talos version name the same installer, as far as the
// references tell. A schematic identifies the content on every host.
func sameInstaller(current InstallerReference, wanted InstallerReference) bool {
	if current.Schematic != "" || wanted.Schematic != "" {
		return current.Schematic == wanted.Schematic
	}

	return current.Repository == wanted.Repository && current.Tag == wanted.Tag &&
		(current.Digest == "" || wanted.Digest == "" || current.Digest == wanted.Digest)
}
