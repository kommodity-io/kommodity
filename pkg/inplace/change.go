package inplace

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
)

const (
	specField       = "spec"
	templateField   = "template"
	templateSuffix  = "Template"
	providerIDField = "providerID"

	machineVersion       = "version"
	machineFailureDomain = "failureDomain"
)

// change is the difference between a machine, or a pool of machines, and what is wanted.
type change struct {
	// covered are the changed fields the handler can update in place.
	covered []string
	// remaining are the changed fields that need a new machine.
	remaining []string
	// infrastructureKind is the kind of the infrastructure machine.
	infrastructureKind string
	// currentConfig and wantedConfig are the machine configurations.
	currentConfig bootstrapv1.TalosConfigSpec
	wantedConfig  bootstrapv1.TalosConfigSpec
	// kubernetes is the wanted Kubernetes version.
	kubernetes string
}

// replacesOnly reports a change with nothing in it that belongs to an in-place update. Replacing the machines is what
// the user asked for then, also when the owner opted in.
func (c change) replacesOnly() bool {
	return len(c.remaining) > 0 && len(c.covered) == 0
}

func (c change) checkSplit() error {
	if len(c.remaining) == 0 {
		return nil
	}

	return refuse(ErrMixedChange,
		"split this change: %s can only change by replacing machines, and %s can be updated in place. "+
			"Apply them one after the other",
		strings.Join(c.remaining, ", "), strings.Join(c.covered, ", "))
}

// comparison is one pair of objects with the patch the handler returned for it.
type comparison struct {
	name    string
	current any
	wanted  any
	patch   runtimehooksv1.Patch
	path    []string
	// only names the fields Cluster API compares. Empty means all.
	only []string
}

func changeOfMachine(
	request *runtimehooksv1.CanUpdateMachineRequest,
	response *runtimehooksv1.CanUpdateMachineResponse,
) (change, error) {
	result := change{
		infrastructureKind: request.Current.Machine.Spec.InfrastructureRef.Kind,
		kubernetes:         request.Desired.Machine.Spec.Version,
	}

	return result.compare([]string{specField}, request.Current.BootstrapConfig, request.Desired.BootstrapConfig,
		comparison{
			name: "Machine", current: request.Current.Machine, wanted: request.Desired.Machine,
			patch: response.MachinePatch,
			only:  []string{machineVersion, machineFailureDomain},
		},
		comparison{
			name: "TalosConfig", current: request.Current.BootstrapConfig, wanted: request.Desired.BootstrapConfig,
			patch: response.BootstrapConfigPatch,
		},
		comparison{
			name:    request.Current.Machine.Spec.InfrastructureRef.Kind,
			current: request.Current.InfrastructureMachine, wanted: request.Desired.InfrastructureMachine,
			patch: response.InfrastructureMachinePatch,
		})
}

func changeOfMachineSet(
	request *runtimehooksv1.CanUpdateMachineSetRequest,
	response *runtimehooksv1.CanUpdateMachineSetResponse,
) (change, error) {
	kind := strings.TrimSuffix(request.Current.MachineSet.Spec.Template.Spec.InfrastructureRef.Kind, templateSuffix)
	result := change{
		infrastructureKind: kind,
		kubernetes:         request.Desired.MachineSet.Spec.Template.Spec.Version,
	}

	return result.compare([]string{specField, templateField, specField},
		request.Current.BootstrapConfigTemplate, request.Desired.BootstrapConfigTemplate,
		comparison{
			name: "Machine", current: request.Current.MachineSet, wanted: request.Desired.MachineSet,
			patch: response.MachineSetPatch,
			only:  []string{machineVersion, machineFailureDomain},
		},
		comparison{
			name:    "TalosConfig",
			current: request.Current.BootstrapConfigTemplate, wanted: request.Desired.BootstrapConfigTemplate,
			patch: response.BootstrapConfigTemplatePatch,
		},
		comparison{
			name:    kind,
			current: request.Current.InfrastructureMachineTemplate, wanted: request.Desired.InfrastructureMachineTemplate,
			patch: response.InfrastructureMachineTemplatePatch,
		})
}

// compare sorts the changed fields of each pair below path, and decodes the machine configurations.
func (c change) compare(
	path []string,
	currentConfig runtime.RawExtension,
	wantedConfig runtime.RawExtension,
	pairs ...comparison,
) (change, error) {
	for _, pair := range pairs {
		pair.path = path

		covered, remaining, err := pair.fields()
		if err != nil {
			return change{}, err
		}

		c.covered = append(c.covered, covered...)
		c.remaining = append(c.remaining, remaining...)
	}

	err := decodeAt(currentConfig, path, &c.currentConfig)
	if err != nil {
		return change{}, err
	}

	err = decodeAt(wantedConfig, path, &c.wantedConfig)
	if err != nil {
		return change{}, err
	}

	return c, nil
}

// fields returns the names of the changed fields, first those the patch covers. The handler patches whole fields.
func (p comparison) fields() ([]string, []string, error) {
	current, err := objectAt(p.current, p.path)
	if err != nil {
		return nil, nil, err
	}

	wanted, err := objectAt(p.wanted, p.path)
	if err != nil {
		return nil, nil, err
	}

	patched := map[string]any{}

	if p.patch.IsDefined() {
		patched, err = objectAt(json.RawMessage(p.patch.Patch), p.path)
		if err != nil {
			return nil, nil, err
		}
	}

	var covered, remaining []string

	for _, field := range p.changed(current, wanted) {
		name := p.name + " " + field

		if _, inPlace := patched[field]; inPlace {
			covered = append(covered, name)
		} else {
			remaining = append(remaining, name)
		}
	}

	return covered, remaining, nil
}

// changed returns the sorted names of the fields that differ and that Cluster API compares.
func (p comparison) changed(current map[string]any, wanted map[string]any) []string {
	names := maps.Clone(current)
	maps.Copy(names, wanted)
	maps.DeleteFunc(names, func(field string, _ any) bool {
		return field == providerIDField ||
			len(p.only) > 0 && !slices.Contains(p.only, field) ||
			reflect.DeepEqual(current[field], wanted[field])
	})

	return slices.Sorted(maps.Keys(names))
}

// objectAt returns the object below path in the JSON form of value, empty when there is none.
func objectAt(value any, path []string) (map[string]any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("failed to encode object: %w", err)
	}

	var object map[string]any

	err = json.Unmarshal(raw, &object)
	if err != nil {
		return nil, fmt.Errorf("failed to decode object: %w", err)
	}

	nested, found, err := unstructured.NestedMap(object, path...)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", strings.Join(path, "."), err)
	}

	if !found {
		return map[string]any{}, nil
	}

	return nested, nil
}

func decodeAt(value any, path []string, into *bootstrapv1.TalosConfigSpec) error {
	object, err := objectAt(value, path)
	if err != nil {
		return err
	}

	raw, err := json.Marshal(object)
	if err != nil {
		return fmt.Errorf("failed to encode TalosConfig: %w", err)
	}

	err = json.Unmarshal(raw, into)
	if err != nil {
		return fmt.Errorf("failed to decode TalosConfig: %w", err)
	}

	return nil
}

// configOfMachine decodes the machine configuration from an UpdateMachine request.
func configOfMachine(config runtime.RawExtension) (bootstrapv1.TalosConfigSpec, error) {
	spec := bootstrapv1.TalosConfigSpec{}

	return spec, decodeAt(config, []string{specField}, &spec)
}
