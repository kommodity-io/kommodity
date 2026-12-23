package inplace

import (
	"errors"
	"fmt"
)

// Reasons a wanted upgrade is refused. They are carried by a RefusedError.
var (
	// ErrInvalidVersion indicates a version that is not a full semantic version.
	ErrInvalidVersion = errors.New("invalid version")
	// ErrTalosDowngrade indicates a Talos target older than the running version.
	ErrTalosDowngrade = errors.New("talos downgrade")
	// ErrTalosMinorSkip indicates a Talos target more than one minor above the running version.
	ErrTalosMinorSkip = errors.New("talos upgrade skips a minor version")
	// ErrTalosUpgradePath indicates that Talos itself does not support the upgrade, or that this build does not know
	// the target release.
	ErrTalosUpgradePath = errors.New("talos upgrade path not supported")
	// ErrKubernetesDowngrade indicates a Kubernetes target older than the running version.
	ErrKubernetesDowngrade = errors.New("kubernetes downgrade")
	// ErrKubernetesMinorSkip indicates a Kubernetes target more than one minor above the running version.
	ErrKubernetesMinorSkip = errors.New("kubernetes upgrade skips a minor version")
	// ErrKubernetesUnsupported indicates a Kubernetes version the target Talos release does not support.
	ErrKubernetesUnsupported = errors.New("kubernetes version not supported by talos")
	// ErrInstallerReference indicates an installer reference whose tag does not name the target Talos version.
	ErrInstallerReference = errors.New("invalid installer reference")
	// ErrInstallerInvalid indicates an installer image whose content cannot be used.
	ErrInstallerInvalid = errors.New("invalid installer image")
	// ErrInstallerVersion indicates an installer that contains another Talos version than the target.
	ErrInstallerVersion = errors.New("installer contains another talos version")
	// ErrInstallerNotRun indicates another installer for the Talos version the node already runs. It would not be run.
	ErrInstallerNotRun = errors.New("installer changes without a talos version change")
	// ErrPlatformMismatch indicates an installer built for another platform than the infrastructure.
	ErrPlatformMismatch = errors.New("installer platform mismatch")
	// ErrUnsupportedInfrastructure indicates an infrastructure kind without in-place upgrade support.
	ErrUnsupportedInfrastructure = errors.New("unsupported infrastructure kind")
	// ErrUnsupportedArchitecture indicates a CPU architecture Talos has no installer for.
	ErrUnsupportedArchitecture = errors.New("unsupported architecture")
	// ErrUnknownStrategy indicates an upgrade strategy annotation with an unknown value.
	ErrUnknownStrategy = errors.New("unknown upgrade strategy")
	// ErrMixedChange indicates a change of which one part needs new machines and another can be made in place.
	ErrMixedChange = errors.New("change mixes replacement and in-place update")
	// ErrNoInstaller indicates a machine configuration that names no installer image.
	ErrNoInstaller = errors.New("no installer image")
	// ErrRolloutStrategy indicates a rolling update that would create machines or take down several at a time.
	ErrRolloutStrategy = errors.New("unsuitable rolling update strategy")
	// ErrControlPlaneKind indicates a cluster whose control plane is not a TalosControlPlane.
	ErrControlPlaneKind = errors.New("unsupported control plane kind")
	// ErrSchematicChange indicates an installer that would change the image schematic of the node.
	ErrSchematicChange = errors.New("schematic change")
)

// Conditions under which the caller has to ask again later. Neither is a RefusedError.
var (
	// ErrInstallerPending indicates that the inspection of an installer image has not finished.
	ErrInstallerPending = errors.New("installer image is still being inspected")
	// ErrInstallerUnavailable indicates that an installer image could not be downloaded. The inspector retries.
	ErrInstallerUnavailable = errors.New("installer image could not be downloaded")
)

var (
	errNoSection          = errors.New("vmlinuz.efi lacks a section")
	errSectionTooLarge    = errors.New("a section of vmlinuz.efi is too large")
	errNoTalosVersion     = errors.New("the os-release file in vmlinuz.efi names no Talos version")
	errTruncated          = errors.New("vmlinuz.efi is truncated")
	errMalformedPE        = errors.New("vmlinuz.efi is not a valid PE file")
	errNotRegularFile     = errors.New("vmlinuz.efi is not a regular file")
	errNoKernel           = errors.New("the image has no vmlinuz.efi for this architecture")
	errPlatformCount      = errors.New("the kernel command line must name exactly one talos.platform")
	errLayerTooLarge      = errors.New("image layer is larger than allowed")
	errExternalExtension  = errors.New("kommodity does not support external runtime extensions")
	errUnknownHook        = errors.New("unknown runtime hook")
	errHookFailed         = errors.New("in-place update hook failed")
	errNoAddresses        = errors.New("the machine has no addresses")
	errRegistryAuthFormat = errors.New("registry auth file is not a valid Docker config.json")
)

// RefusedError reports an upgrade that must not start until the user changes something.
// Reason is one of the sentinel errors of this package and is matched by errors.Is.
type RefusedError struct {
	Reason  error
	Message string
}

// Error returns the message for the user, which names the versions or image and what to change.
func (e *RefusedError) Error() string {
	return e.Message
}

// Unwrap returns the reason.
func (e *RefusedError) Unwrap() error {
	return e.Reason
}

func refuse(reason error, format string, args ...any) error {
	return &RefusedError{Reason: reason, Message: fmt.Sprintf(format, args...)}
}
