package inplace

import (
	"bytes"
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	cmdlineSection = ".cmdline"
	platformParam  = "talos.platform="

	// peHeaderLimit bounds the part of the file that is buffered to read the section table.
	// The table of a Talos UKI ends within the first 2 KiB.
	peHeaderLimit = 64 << 10
	// cmdlineLimit bounds the kernel command line. Linux accepts at most 4 KiB on the supported architectures.
	cmdlineLimit = 64 << 10
)

// readKernelArgs reads the kernel command line from a unified kernel image without buffering the image.
// Talos UKIs carry one more .cmdline section per boot profile. The first one is what the installer uses.
//
//nolint:nonamedreturns // The deferred recover sets the results.
func readKernelArgs(uki io.Reader) (args []string, err error) {
	// debug/pe is not hardened against hostile input, and a panic here would take kommodity down.
	defer func() {
		if recover() != nil {
			args, err = nil, errMalformedPE
		}
	}()

	header, err := io.ReadAll(io.LimitReader(uki, peHeaderLimit))
	if err != nil {
		return nil, fmt.Errorf("failed to read vmlinuz.efi: %w", err)
	}

	file, err := pe.NewFile(bytes.NewReader(header))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errMalformedPE, err)
	}

	section := file.Section(cmdlineSection)
	if section == nil {
		return nil, errNoCmdline
	}

	// The raw size is padded to the file alignment. The virtual size is the real length.
	length := min(section.Size, section.VirtualSize)
	if length > cmdlineLimit {
		return nil, errCmdlineTooLarge
	}

	content := io.MultiReader(bytes.NewReader(header), uki)

	_, err = io.CopyN(io.Discard, content, int64(section.Offset))
	if err != nil {
		return nil, truncated(err)
	}

	cmdline := make([]byte, length)

	_, err = io.ReadFull(content, cmdline)
	if err != nil {
		return nil, truncated(err)
	}

	return strings.Fields(strings.TrimRight(string(cmdline), "\x00")), nil
}

func truncated(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errTruncated
	}

	return fmt.Errorf("failed to read vmlinuz.efi: %w", err)
}

func platformFromArgs(args []string) (string, error) {
	platform := ""

	for _, arg := range args {
		value, found := strings.CutPrefix(arg, platformParam)
		if !found {
			continue
		}

		if value == "" || platform != "" && platform != value {
			return "", errPlatformCount
		}

		platform = value
	}

	if platform == "" {
		return "", errPlatformCount
	}

	return platform, nil
}
