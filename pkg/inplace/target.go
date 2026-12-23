package inplace

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/distribution/reference"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	"go.yaml.in/yaml/v3"
)

const (
	unattendedInstallKind = "UnattendedInstallConfig"
	jsonPatchRemove       = "remove"
)

// target is what a machine should run.
type target struct {
	versions  Versions
	installer InstallerReference
}

// targetOf reads the wanted versions and the installer from a machine configuration and the version of its Machine.
func targetOf(config bootstrapv1.TalosConfigSpec, kubernetes string) (target, error) {
	image := installerImageOf(config)
	if image == "" {
		return target{}, refuse(ErrNoInstaller,
			"the machine configuration names no installer image, so a new Talos version would never be installed: "+
				"set talos.installerImage to an installer for the wanted Talos version")
	}

	version := wantedTalos(config, image)
	if version == "" {
		return target{}, refuse(ErrInstallerReference,
			"installer image %q has no tag with a Talos version: use <repository>:v1.2.3, "+
				"optionally followed by a suffix such as -custom2 and a digest", image)
	}

	installer, err := ParseInstallerReference(image, version)
	if err != nil {
		return target{}, err
	}

	if kubernetes == "" {
		return target{}, refuse(ErrInvalidVersion, "no Kubernetes version is set: set one in the form v1.2.3")
	}

	return target{
		versions:  Versions{Talos: installer.TalosVersion(), Kubernetes: kubernetes},
		installer: installer,
	}, nil
}

// wantedTalos returns the Talos version a configuration asks for. A full talosVersion decides, and the installer has
// to match it. A minor version such as v1.14 only bounds the version of the installer.
func wantedTalos(config bootstrapv1.TalosConfigSpec, image string) string {
	full, isFull := talosVersionOf(config.TalosVersion)
	if isFull {
		return full
	}

	fromTag := versionOfImage(image)
	if config.TalosVersion != "" && !strings.HasPrefix(fromTag, strings.TrimSuffix(config.TalosVersion, ".")+".") {
		return config.TalosVersion
	}

	return fromTag
}

// versionOfImage returns the Talos version in the tag of an image, empty when there is none.
func versionOfImage(image string) string {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return ""
	}

	tagged, isTagged := named.(reference.Tagged)
	if !isTagged {
		return ""
	}

	version, _ := talosVersionOf(tagged.Tag())

	return version
}

// installerImageOf returns the installer image that a TalosConfig names itself. The rendered configuration cannot tell,
// because the generator fills in a default image for some Talos versions.
//
// Talos reads an UnattendedInstallConfig document before machine.install. Patches apply in the order of the CABPT
// controller: the data, the JSON patches, then the strategic patches.
func installerImageOf(config bootstrapv1.TalosConfigSpec) string {
	images := installerImages{}
	images.readDocuments(config.Data)

	for _, patch := range config.ConfigPatches {
		images.readJSONPatch(patch.Op, patch.Path, patch.Value.Raw)
	}

	for _, patch := range config.StrategicPatches {
		images.readDocuments(patch)
	}

	if images.document != "" {
		return images.document
	}

	return images.install
}

type installerImages struct {
	document string
	install  string
}

// configDocument holds the fields of a Talos configuration document that name an installer.
type configDocument struct {
	Kind      string `yaml:"kind"`
	Installer struct {
		Image string `yaml:"image"`
	} `yaml:"installer"`
	Machine struct {
		Install struct {
			Image string `yaml:"image"`
		} `yaml:"install"`
	} `yaml:"machine"`
}

type jsonPatchOperation struct {
	Op    string `yaml:"op"`
	Path  string `yaml:"path"`
	Value any    `yaml:"value"`
}

// readDocuments reads YAML documents. CABPT also takes a JSON patch list where it takes a strategic patch.
// What cannot be parsed is skipped: CABPT reports it when it renders the configuration.
func (i *installerImages) readDocuments(content string) {
	decoder := yaml.NewDecoder(strings.NewReader(content))

	for {
		var node yaml.Node

		err := decoder.Decode(&node)
		if err != nil {
			return
		}

		var operations []jsonPatchOperation

		err = node.Decode(&operations)
		if err == nil {
			i.readOperations(operations)

			continue
		}

		document := configDocument{}

		err = node.Decode(&document)
		if err == nil {
			i.readDocument(document)
		}
	}
}

func (i *installerImages) readDocument(document configDocument) {
	switch document.Kind {
	case unattendedInstallKind:
		i.document = cmp.Or(document.Installer.Image, i.document)
	case "":
		i.install = cmp.Or(document.Machine.Install.Image, i.install)
	}
}

func (i *installerImages) readOperations(operations []jsonPatchOperation) {
	for _, operation := range operations {
		raw, err := json.Marshal(operation.Value)
		if err == nil {
			i.readJSONPatch(operation.Op, operation.Path, raw)
		}
	}
}

// readJSONPatch reads an operation on machine, machine.install or machine.install.image.
func (i *installerImages) readJSONPatch(operation string, path string, value []byte) {
	const imagePath = "/machine/install/image"

	rest, below := strings.CutPrefix(imagePath, path)
	if !below || rest != "" && !strings.HasPrefix(rest, "/") {
		return
	}

	if operation == jsonPatchRemove {
		i.install = ""

		return
	}

	var current any

	err := json.Unmarshal(value, &current)
	if err != nil {
		return
	}

	for _, field := range strings.FieldsFunc(rest, func(char rune) bool { return char == '/' }) {
		object, _ := current.(map[string]any)
		current = object[field]
	}

	image, isString := current.(string)
	if isString && image != "" {
		i.install = image
	}
}
