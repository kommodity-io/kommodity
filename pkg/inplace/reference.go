package inplace

import (
	"regexp"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

const (
	factoryHost            = "factory.talos.dev"
	schematicMatchPosition = 1
)

// factoryRepository matches the repositories an image factory serves, on any host: factory.talos.dev, a self-hosted
// factory or a mirror. Examples are installer/<schematic> and hcloud-installer/<schematic>.
var factoryRepository = regexp.MustCompile(`(?:^|/)(?:[a-z0-9-]+-)?installer(?:-secureboot)?/([0-9a-f]{64})$`)

// InstallerReference is an installer image reference whose tag is exactly the target Talos version.
type InstallerReference struct {
	// Repository is the fully qualified repository, such as factory.talos.dev/hcloud-installer/<schematic>.
	Repository string
	// Tag is the Talos version, such as v1.14.9.
	Tag string
	// Digest is set when the reference pins one, such as sha256:<hex>.
	Digest string
	// Schematic is the image factory schematic ID, empty for an installer that no factory built.
	Schematic string
}

// ParseInstallerReference parses an installer reference and checks that its tag is exactly the target Talos version.
// Accepted forms are repo:tag and repo:tag@sha256:<hex>. Every refusal is a *RefusedError.
func ParseInstallerReference(image string, targetTalos string) (InstallerReference, error) {
	version, err := parseVersion(targetTalos)
	if err != nil {
		return InstallerReference{}, refuse(ErrInvalidVersion,
			"target Talos version %q is not a full version: set it in the form v1.2.3", targetTalos)
	}

	wantTag := versionPrefix + version.String()

	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return InstallerReference{}, refuse(ErrInstallerReference,
			"installer image %q is not a valid image reference (%v): use <repository>:%s", image, err, wantTag)
	}

	tagged, isTagged := named.(reference.Tagged)
	if !isTagged {
		return InstallerReference{}, refuse(ErrInstallerReference,
			"installer image %q has no tag: use <repository>:%s, optionally followed by @sha256:<digest>", image, wantTag)
	}

	if tagged.Tag() != wantTag {
		return InstallerReference{}, refuse(ErrInstallerReference,
			"installer image %q has tag %q but the target Talos version is %s: the tag must be exactly %s",
			image, tagged.Tag(), wantTag, wantTag)
	}

	parsed := InstallerReference{Repository: named.Name(), Tag: tagged.Tag()}

	if digested, isDigested := named.(reference.Digested); isDigested {
		if digested.Digest().Algorithm() != digest.SHA256 {
			return InstallerReference{}, refuse(ErrInstallerReference,
				"installer image %q uses a %s digest: use a sha256 digest", image, digested.Digest().Algorithm())
		}

		parsed.Digest = digested.Digest().String()
	}

	match := factoryRepository.FindStringSubmatch(reference.Path(named))
	if match != nil {
		parsed.Schematic = match[schematicMatchPosition]
	} else if reference.Domain(named) == factoryHost {
		return InstallerReference{}, refuse(ErrInstallerReference,
			"installer image %q names no schematic: use %s/<platform>-installer/<schematic>:%s", image, factoryHost, wantTag)
	}

	return parsed, nil
}

// String returns the reference as repo:tag, followed by @digest when one is pinned.
func (r InstallerReference) String() string {
	image := r.Repository + ":" + r.Tag
	if r.Digest == "" {
		return image
	}

	return image + "@" + r.Digest
}

// WithDigest returns the reference pinned to the given digest.
func (r InstallerReference) WithDigest(imageDigest string) InstallerReference {
	r.Digest = imageDigest

	return r
}
