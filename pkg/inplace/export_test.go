package inplace

import (
	"bytes"
	"io"

	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
)

// The parts of the inspector that read image content, for the fuzz tests.

// ReadKernelImage returns the platform and the Talos version of a unified kernel image.
func ReadKernelImage(uki io.Reader) (string, string, error) {
	kernel, err := readKernelImage(uki)
	if err != nil {
		return "", "", err
	}

	platform, err := platformFromArgs(kernel.args)

	return platform, kernel.talosVersion, err
}

// ScanArchive looks for a file in a compressed layer and returns the Talos version of the kernel image in it.
func ScanArchive(layer []byte, file string, maxUncompressed int64) (string, bool, error) {
	kernel, found, err := scanArchive(bytes.NewReader(layer), file, maxUncompressed)

	return kernel.talosVersion, found, err
}

// WantedOf returns the installer and the Talos version a TalosConfig asks for.
func WantedOf(config bootstrapv1.TalosConfigSpec, kubernetes string) (InstallerReference, Versions, error) {
	wanted, err := targetOf(config, kubernetes)

	return wanted.installer, wanted.versions, err
}
