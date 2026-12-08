package install_test

import (
	"os"
	"reflect"
	"strings"
	"testing"

	apiv1alpha1 "github.com/kommodity-io/kommodity/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const crdManifestPath = "crd.yaml"

func TestCRDManifestMatchesPublishedTypes(t *testing.T) {
	t.Parallel()

	schema := crdSchemaProperties(t)

	t.Run("group and names", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, apiv1alpha1.GroupName, schema.group, "the CRD serves the published group")
		assert.Equal(t, apiv1alpha1.ClusterInfoKind, schema.kind, "the CRD serves the published kind")
		assert.Equal(t, "ClusterInfoList", schema.listKind, "the CRD lists the published list kind")
		assert.Equal(t, "clusterinfos", schema.plural, "the CRD serves the expected plural")
	})

	t.Run("status fields", func(t *testing.T) {
		t.Parallel()

		expected := jsonTagNames[apiv1alpha1.ClusterInfoStatus](t)
		assert.ElementsMatch(t, expected, keysOf(schema.statusProperties),
			"every status field exists on both the typed ClusterInfoStatus and the CRD schema")
	})

	t.Run("spec has no fields", func(t *testing.T) {
		t.Parallel()

		expected := jsonTagNames[apiv1alpha1.ClusterInfoSpec](t)
		assert.Empty(t, expected, "ClusterInfoSpec stays the empty mirror spec")
		assert.Empty(t, keysOf(schema.specProperties), "the CRD schema keeps spec field-less")
	})

	t.Run("condition fields", func(t *testing.T) {
		t.Parallel()

		expected := jsonTagNames[metav1.Condition](t)
		assert.ElementsMatch(t, expected, keysOf(schema.conditionProperties),
			"the schema conditions item matches metav1.Condition's fields")
	})
}

type crdSchema struct {
	group               string
	kind                string
	listKind            string
	plural              string
	statusProperties    map[string]any
	specProperties      map[string]any
	conditionProperties map[string]any
}

func crdSchemaProperties(t *testing.T) crdSchema {
	t.Helper()

	raw, err := os.ReadFile(crdManifestPath)
	require.NoError(t, err, "the embedded CRD manifest must be readable")

	manifest := map[string]any{}
	require.NoError(t, yaml.Unmarshal(raw, &manifest), "the CRD manifest must be valid YAML")

	spec, specOK := manifest["spec"].(map[string]any)
	require.True(t, specOK, "the manifest has a spec")

	names, namesOK := spec["names"].(map[string]any)
	require.True(t, namesOK, "the manifest has names")

	versions, versionsOK := spec["versions"].([]any)
	require.True(t, versionsOK, "the manifest has versions")
	require.NotEmpty(t, versions, "the manifest serves at least one version")

	version, versionOK := versions[0].(map[string]any)
	require.True(t, versionOK, "the first version is a map")

	schema, schemaOK := version["schema"].(map[string]any)
	require.True(t, schemaOK, "the first version has a schema")

	openAPI, openAPIOK := schema["openAPIV3Schema"].(map[string]any)
	require.True(t, openAPIOK, "the schema is an openAPIV3Schema")

	properties, propertiesOK := openAPI["properties"].(map[string]any)
	require.True(t, propertiesOK, "the schema has properties")

	statusProperties, statusOK := properties["status"].(map[string]any)
	require.True(t, statusOK, "the schema has a status")

	statusFields, statusFieldsOK := statusProperties["properties"].(map[string]any)
	require.True(t, statusFieldsOK, "status has properties")

	specProperties, specFieldsOK := properties["spec"].(map[string]any)
	require.True(t, specFieldsOK, "the schema has a spec")

	specFields, _ := specProperties["properties"].(map[string]any)

	conditionProperties := conditionItemProperties(t, statusFields)

	return crdSchema{
		group:               stringField(t, spec, "group"),
		kind:                stringField(t, names, "kind"),
		listKind:            stringField(t, names, "listKind"),
		plural:              stringField(t, names, "plural"),
		statusProperties:    statusFields,
		specProperties:      specFields,
		conditionProperties: conditionProperties,
	}
}

func conditionItemProperties(t *testing.T, statusFields map[string]any) map[string]any {
	t.Helper()

	conditions, conditionsOK := statusFields["conditions"].(map[string]any)
	require.True(t, conditionsOK, "status has conditions")

	items, itemsOK := conditions["items"].(map[string]any)
	require.True(t, itemsOK, "conditions has items")

	itemProperties, itemPropertiesOK := items["properties"].(map[string]any)
	require.True(t, itemPropertiesOK, "the condition item has properties")

	return itemProperties
}

// jsonTagNames lists the struct's JSON field names, skipping inline metadata.
func jsonTagNames[T any](t *testing.T) []string {
	t.Helper()

	rt := reflect.TypeFor[T]()

	names := make([]string, 0, rt.NumField())
	for field := range rt.Fields() {
		tag, ok := field.Tag.Lookup("json")
		if !ok {
			continue
		}

		name, _, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}

		names = append(names, name)
	}

	return names
}

func keysOf(properties map[string]any) []string {
	keys := make([]string, 0, len(properties))
	for key := range properties {
		keys = append(keys, key)
	}

	return keys
}

func stringField(t *testing.T, m map[string]any, field string) string {
	t.Helper()

	value, ok := m[field].(string)
	require.True(t, ok, "the manifest has a %s string", field)

	return value
}
