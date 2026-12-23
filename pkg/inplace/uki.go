package inplace

import (
	"bytes"
	"cmp"
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

const (
	cmdlineSection   = ".cmdline"
	osReleaseSection = ".osrel"
	platformParam    = "talos.platform="
	versionField     = "VERSION_ID="

	// peHeaderLimit bounds the part of the file that is buffered to read the section table.
	// The table of a Talos UKI ends within the first 2 KiB.
	peHeaderLimit = 64 << 10
	// sectionLimit bounds a section that is read into memory. Linux accepts at most a 4 KiB command line on the
	// supported architectures, and the os-release file of Talos has a few hundred bytes.
	sectionLimit = 64 << 10
)

// kernelImage is what a unified kernel image says about itself.
type kernelImage struct {
	// args is the kernel command line.
	args []string
	// talosVersion is VERSION_ID of the os-release file, the version Talos was built as.
	talosVersion string
}

// readKernelImage reads the kernel command line and the Talos version from a unified kernel image without buffering
// the image. Talos UKIs carry one more .cmdline section per boot profile. The first one is what the installer uses.
//
//nolint:nonamedreturns // The deferred recover sets the results.
func readKernelImage(uki io.Reader) (kernel kernelImage, err error) {
	// debug/pe is not hardened against hostile input, and a panic here would take kommodity down.
	defer func() {
		if recover() != nil {
			kernel, err = kernelImage{}, errMalformedPE
		}
	}()

	header, err := io.ReadAll(io.LimitReader(uki, peHeaderLimit))
	if err != nil {
		return kernelImage{}, fmt.Errorf("failed to read vmlinuz.efi: %w", err)
	}

	file, err := pe.NewFile(bytes.NewReader(header))
	if err != nil {
		return kernelImage{}, fmt.Errorf("%w: %w", errMalformedPE, err)
	}

	sections, err := readSections(io.MultiReader(bytes.NewReader(header), uki), file, cmdlineSection, osReleaseSection)
	if err != nil {
		return kernelImage{}, err
	}

	version, err := versionFromOSRelease(sections[osReleaseSection])
	if err != nil {
		return kernelImage{}, err
	}

	return kernelImage{args: strings.Fields(sections[cmdlineSection]), talosVersion: version}, nil
}

// readSections reads the first section of each name from the start of a PE file, in the order they have in the file.
func readSections(content io.Reader, file *pe.File, names ...string) (map[string]string, error) {
	sections := make([]*pe.Section, 0, len(names))

	for _, name := range names {
		section := file.Section(name)
		if section == nil {
			return nil, fmt.Errorf("%w: %s", errNoSection, name)
		}

		sections = append(sections, section)
	}

	slices.SortFunc(sections, func(a *pe.Section, b *pe.Section) int { return cmp.Compare(a.Offset, b.Offset) })

	result := make(map[string]string, len(names))
	position := int64(0)

	for _, section := range sections {
		// The raw size is padded to the file alignment. The virtual size is the real length.
		length := min(section.Size, section.VirtualSize)
		if length > sectionLimit {
			return nil, fmt.Errorf("%w: %s", errSectionTooLarge, section.Name)
		}

		// Overlapping sections make the distance negative.
		distance := int64(section.Offset) - position
		if distance < 0 {
			return nil, errMalformedPE
		}

		_, err := io.CopyN(io.Discard, content, distance)
		if err != nil {
			return nil, truncated(err)
		}

		data := make([]byte, length)

		_, err = io.ReadFull(content, data)
		if err != nil {
			return nil, truncated(err)
		}

		position = int64(section.Offset) + int64(length)
		result[section.Name] = strings.TrimRight(string(data), "\x00")
	}

	return result, nil
}

// versionFromOSRelease returns the Talos version an os-release file names.
func versionFromOSRelease(content string) (string, error) {
	for line := range strings.Lines(content) {
		value, found := strings.CutPrefix(strings.TrimSpace(line), versionField)
		if !found {
			continue
		}

		version, valid := talosVersionOf(strings.Trim(value, `"'`))
		if !valid {
			return "", fmt.Errorf("%w: %q", errNoTalosVersion, value)
		}

		return version, nil
	}

	return "", errNoTalosVersion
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
