//nolint:cyclop,gosec,paralleltest,tparallel // Tables of values, and paths named by the caller.
package inplace_test

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const (
	// CHART_RUNS is how many random values are rendered, CHART_SEED the first seed, and CHART the chart. CHART_TALOSCTL is
	// a folder with talosctl-v1.13, talosctl-v1.14 and so on. Without the one for a version its configs are only built.
	chartRunsVariable     = "CHART_RUNS"
	chartSeedVariable     = "CHART_SEED"
	chartVariable         = "CHART"
	chartTalosctlVariable = "CHART_TALOSCTL"

	defaultChart = "../../charts/kommodity-cluster"
	chartImage   = "factory.talos.dev/hcloud-installer/" + testSchematic + ":"
	inPlaceValue = "InPlace"
)

// clearFailure is an error that a template raises on purpose, and unclear what Helm and Go say on their own.
var (
	clearFailure   = regexp.MustCompile(`execution error at \(`)
	unclearFailure = regexp.MustCompile(
		`nil pointer|wrong type|index out of range|can't evaluate|YAML parse error|cannot unmarshal|interface conversion|` +
			`error calling (index|dig|semverCompare|mustMergeOverwrite|len|sub|fromJson|required: runtime)`)
	fullTalos = regexp.MustCompile(`^v?1\.\d+\.\d+(-(alpha|beta|rc)\.\d+)?$`)
)

type chartValues map[string]any

// set writes a value at a path such as "talos.version".
func (v chartValues) set(path string, value any) {
	keys := strings.Split(path, ".")
	current := map[string]any(v)

	for _, key := range keys[:len(keys)-1] {
		next, exists := current[key].(map[string]any)
		if !exists {
			next = map[string]any{}
			current[key] = next
		}

		current = next
	}

	current[keys[len(keys)-1]] = value
}

func (v chartValues) copied() chartValues {
	encoded, err := yaml.Marshal(v)
	must(err)

	result := map[string]any{}
	must(yaml.Unmarshal(encoded, &result))

	return result
}

func oneOf[T any](random *rand.Rand, choices ...T) T { return choices[random.IntN(len(choices))] }

// chartCase is a set of values, and what is known about it.
type chartCase struct {
	values chartValues
	// mistake says why the render has to fail, empty when it is not known to be wrong.
	mistake string
}

func (c *chartCase) wrong(mistake string) { c.mistake = mistake }

// randomValues draws values for a cluster on Hetzner. Parts that the chart hands to Talos as they are stay valid, so
// that a config that Talos refuses is the fault of the chart.
//
//nolint:funlen // One draw after the other.
func randomValues(random *rand.Rand) *chartCase {
	result := &chartCase{values: chartValues{}}
	values := result.values
	chance := func(percent int) bool { return random.IntN(100) < percent }
	inPlace := chance(65)
	// Talos before 1.13 does not know the EnvironmentConfig that the chart renders for the log level.
	version := oneOf(random, "v1.14.9", "v1.14.9", "v1.14.2", "1.14.6", "v1.13.10", "v1.13.4", "v1.14.0-rc.1")

	values.set("talos.version", version)
	values.set("kommodity.upgradeStrategy", "Replace")

	if inPlace {
		values.set("kommodity.upgradeStrategy", inPlaceValue)
		values.set("talos.installerImage", installerTag(random, version))
	}

	pools := map[string]any{"default": nil}

	for _, name := range []string{"gpu", "a-b", "x1"}[:random.IntN(4)] {
		pools[name] = map[string]any{"replicas": random.IntN(4), "sku": oneOf(random, "cax21", "cpx32")}
	}

	for _, name := range slices.Sorted(maps.Keys(pools)) {
		pool, _ := pools[name].(map[string]any)
		if pool == nil {
			pool = map[string]any{}
			pools[name] = pool
		}

		randomPool(random, pool, inPlace, version)
	}

	values.set("kommodity.nodepools", pools)

	controlPlane := map[string]any{"replicas": oneOf(random, 1, 3, 5)}
	randomPool(random, controlPlane, inPlace, version)
	delete(controlPlane, "rollingUpdate")
	delete(controlPlane, "autoscaling")
	values.set("kommodity.controlplane", controlPlane)

	// Talos 1.13 has no documents for these.
	if belowDocuments(version) || chance(20) {
		values.set("talos.disableCNI", false)
		values.set("talos.disableKubeProxy", false)
	}

	if chance(25) {
		values.set("kommodity.network.ipv4.public", false)
		values.set("kommodity.network.ipv4.nodeCIDR", oneOf(random, "10.0.0.0/16", "192.168.7.0/24", "10.20.30.64/26"))
	}

	if chance(30) {
		values.set("kommodity.network.nameservers", oneOf[any](random, []string{}, []string{"9.9.9.9"}, nil))
	}

	if chance(20) {
		values.set("kommodity.kms.enabled", true)
		values.set("kommodity.kms.endpoint", "https://kms.example.com:4050")
	}

	if chance(20) {
		values.set("talos.autoBootstrap.enabled", false)
	}

	if chance(15) {
		values.set("kommodity.security.enabled", true)
	}

	if chance(20) {
		values.set("kommodity.global.machineConfig", randomFragment(random, version))
	}

	if chance(15) {
		values.set("talos.allowSchematicChange", oneOf[any](random, true, false, "true"))
	}

	if chance(30) {
		result.breakSomething(random, inPlace)
	}

	return result
}

// belowDocuments reports a Talos before the prereleases of 1.14.
func belowDocuments(version string) bool {
	return versionBelow("v"+strings.TrimPrefix(version, "v"), firstWithDocuments+"-0")
}

func installerTag(random *rand.Rand, version string) string {
	tag := "v" + strings.TrimPrefix(version, "v")

	return oneOf(random, chartImage+tag, chartImage+tag, chartImage+tag+"-custom2",
		chartImage+tag+"@sha256:"+strings.Repeat("ab", 32), "registry.example.com:5000/hcloud-installer:"+tag)
}

// randomPool draws the settings a pool and the control plane have in common.
func randomPool(random *rand.Rand, pool map[string]any, inPlace bool, version string) {
	chance := func(percent int) bool { return random.IntN(100) < percent }

	if chance(12) {
		// Another patch release keeps the documents that the other values need.
		own := oneOf(random, "v1.14.2", "v1.14.6")
		if belowDocuments(version) {
			own = "v1.13.4"
		}

		talos := map[string]any{"version": own}
		if inPlace {
			talos["installerImage"] = installerTag(random, own)
		}

		pool["talos"] = talos
	}

	if !belowDocuments(version) && chance(25) {
		pool["labels"] = map[string]any{"example.com/pool": oneOf(random, "a", "true", "1")}
	}

	if !belowDocuments(version) && chance(15) {
		pool["taints"] = map[string]any{"dedicated": oneOf(random, "gpu:NoSchedule", "x:NoExecute")}
	}

	if chance(15) {
		pool["machineConfig"] = randomFragment(random, version)
	}

	if chance(10) {
		pool["instanceVolumes"] = []any{map[string]any{
			"nameSuffix": "scratch", "diskSelector": "disk.transport == 'nvme'", "minSize": "10GB", "grow": chance(50),
		}}
	}

	if chance(10) {
		pool["kubernetes"] = map[string]any{"version": oneOf(random, "v1.34.6", "v1.35.4")}
	}

	if inPlace && chance(10) {
		pool["rollingUpdate"] = map[string]any{"maxSurge": 0, "maxUnavailable": 1}
	}

	if replicas, set := pool["replicas"]; set && replicas != nil && chance(8) {
		delete(pool, "replicas")
		pool["autoscaling"] = map[string]any{"minReplicas": 1, "maxReplicas": 4}
	}
}

func randomFragment(random *rand.Rand, version string) map[string]any {
	fragments := []map[string]any{
		{"machine": map[string]any{"sysctls": map[string]any{"vm.max_map_count": "262144"}}},
		{"machine": map[string]any{"kernel": map[string]any{"modules": []any{map[string]any{"name": "br_netfilter"}}}}},
		{"extraDocuments": "apiVersion: v1alpha1\nkind: WatchdogTimerConfig\ndevice: /dev/watchdog0\ntimeout: 3m0s\n"},
	}

	if !belowDocuments(version) {
		fragments = append(fragments, map[string]any{"KubeletConfig": map[string]any{
			"extraArgs": map[string]any{"cloud-provider": "external", "max-pods": "200"},
		}})
	}

	return oneOf(random, fragments...)
}

// breakSomething makes one mistake that the chart should know, or one that is merely odd.
//
//nolint:funlen // A table.
func (c *chartCase) breakSomething(random *rand.Rand, inPlace bool) {
	values := c.values

	if inPlace {
		switch random.IntN(10) {
		case 0:
			values.set("talos.installerImage", oneOf(random, "", chartImage, chartImage+"v1.10.0", "installer",
				"registry.example.com:5000/hcloud-installer", chartImage+"latest", " "))
			c.wrong("installer")
		case 1:
			values.set("talos.version", oneOf(random, "v1.14", "1", "latest", "v1.14.9.1", "v2"))
			c.wrong("version")
		case 2:
			values.set("kommodity.nodepools.default.rollingUpdate", oneOf(random, map[string]any{"maxSurge": 1},
				map[string]any{"maxUnavailable": 2}, map[string]any{"maxSurge": "25%", "maxUnavailable": 0}))
			c.wrong("rolling update")
		case 3:
			// The templates of Scaleway and Kubevirt want more values and say so with a nil pointer.
			values.set("kommodity.provider.name", oneOf(random, "Byot", "Azure", "Docker"))
			c.wrong("provider")
		case 4:
			values.set("kommodity.controlplane.machineConfig", oneOf(random,
				map[string]any{"machine": map[string]any{"install": map[string]any{"image": "x"}}},
				map[string]any{"UnattendedInstallConfig": map[string]any{}},
				map[string]any{"extraDocuments": "apiVersion: v1alpha1\nkind: UnattendedInstallConfig\n"}))
			c.wrong("two installers")
		case 5:
			values.set("kommodity.nodepools.default.talos", map[string]any{"version": "v1.11.3"})
			c.wrong("pool without its own installer")
		case 6:
			values.set("talos.installerImage", 5)
			c.wrong("installer")
		case 7:
			values.set("kommodity.nodepools.default.machineConfig", nil)
		case 8:
			values.set("kommodity.controlplane.machineConfig", nil)
		default:
			values.set("kommodity.nodepools", nil)
		}

		return
	}

	switch random.IntN(6) {
	case 0:
		values.set("kommodity.upgradeStrategy", oneOf[any](random, "inplace", "Recreate", true, 1))
		c.wrong("strategy")
	case 1:
		values.set("talos.installerImage", chartImage+"v1.14.9")
		c.wrong("installer without InPlace")
	case 2:
		values.set("kommodity.upgradeStrategy", nil)
	case 3:
		values.set("kommodity.network.ipv4.public", false)
		values.set("kommodity.network.ipv4.nodeCIDR", nil)
		c.wrong("no CIDR")
	case 4:
		values.set("talos.version", oneOf(random, "v1.13.4", "1.13.10"))
		values.set("kommodity.nodepools.default.machineConfig", map[string]any{
			oneOf(random, "KubeletConfig", "SysctlConfig"): map[string]any{},
		})
		c.wrong("a document that Talos 1.13 does not have")
	default:
		values.set("kommodity.nodepools", nil)
	}
}

// leaveMachines changes something that no machine has to be replaced or updated for.
func leaveMachines(random *rand.Rand, values chartValues) string {
	pools := values["kommodity"].(map[string]any)["nodepools"] //nolint:forcetypeassert // Set above.

	switch random.IntN(4) {
	case 0:
		if pools == nil {
			return ""
		}

		pool := pools.(map[string]any)["default"].(map[string]any) //nolint:forcetypeassert // Set above.
		if _, scales := pool["autoscaling"]; scales {
			return ""
		}

		pool["replicas"] = 7

		return "replicas"
	case 1:
		values.set("kommodity.controlplane.healthCheck", map[string]any{"enabled": false})

		return "health check"
	case 2:
		values.set("kommodity.nodepools.added", map[string]any{"replicas": 1, "sku": "cax21"})

		return "another pool"
	default:
		values.set("talos.allowSchematicChange", true)

		return "allow a schematic change"
	}
}

// unnoticed are values that change the config of workers and not the name of its template, so that existing workers
// keep the old config. The chart has always been like that.
//
//nolint:gochecknoglobals // A constant list.
var unnoticed = []string{"network", "security"}

// randomChange changes anything else.
func randomChange(random *rand.Rand, values chartValues) {
	other := randomValues(random).values
	key := oneOf(random, "talos", "kommodity")

	if key == "talos" {
		values[key] = other[key]

		return
	}

	source, _ := other[key].(map[string]any)
	target, _ := values[key].(map[string]any)
	part := oneOf(random, slices.Sorted(maps.Keys(source))...)

	if !slices.Contains(unnoticed, part) {
		target[part] = source[part]
	}
}

type chartObject struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec map[string]any `yaml:"spec"`
}

// exampleValues are the example of the chart for Hetzner. It has a document that Talos has from 1.14, so a user of an
// older version writes that part in another way.
func exampleValues(t *testing.T, chart string, values chartValues) chartValues {
	t.Helper()

	content, err := os.ReadFile(filepath.Join(chart, "values.hetzner.yaml"))
	require.NoError(t, err)

	decoded := map[string]any{}
	require.NoError(t, yaml.Unmarshal(content, &decoded))

	talos, _ := values["talos"].(map[string]any)
	version, _ := talos["version"].(string)

	if fullTalos.MatchString(version) && belowDocuments(version) {
		chartValues(decoded).set("kommodity.global.machineConfig", map[string]any{"machine": map[string]any{
			"kubelet": map[string]any{"extraArgs": map[string]any{"cloud-provider": "external"}},
		}})
	}

	return decoded
}

func chartFolder() string {
	return cmp.Or(os.Getenv(chartVariable), defaultChart)
}

// render returns the objects of the chart, or what Helm says.
func render(t *testing.T, values chartValues) (map[string]chartObject, string) {
	t.Helper()

	chart := chartFolder()
	folder := t.TempDir()
	paths := []string{filepath.Join(folder, "example.yaml"), filepath.Join(folder, "values.yaml")}

	for index, content := range []any{exampleValues(t, chart, values), values} {
		encoded, err := yaml.Marshal(content)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(paths[index], encoded, 0o600))
	}

	var output, problems bytes.Buffer

	command := exec.CommandContext(t.Context(), "helm", "template", "demo", chart, "-f", paths[0], "-f", paths[1])
	command.Stdout, command.Stderr = &output, &problems

	err := command.Run()
	if err != nil {
		return nil, problems.String()
	}

	objects := map[string]chartObject{}
	decoder := yaml.NewDecoder(&output)

	for {
		object := chartObject{}

		err = decoder.Decode(&object)
		if err != nil {
			break
		}

		if object.Kind != "" {
			objects[object.Kind+"/"+object.Metadata.Name] = object
		}
	}

	require.ErrorContains(t, err, "EOF")

	return objects, ""
}

// talosConfigs are the specs that the bootstrap provider makes machine configs of.
func talosConfigs(t *testing.T, objects map[string]chartObject) map[string]map[string]any {
	t.Helper()

	configs := map[string]map[string]any{}

	for name, object := range objects {
		switch object.Kind {
		case "TalosControlPlane":
			outer, _ := object.Spec["controlPlaneConfig"].(map[string]any)
			configs[name], _ = outer["controlplane"].(map[string]any)
		case "TalosConfigTemplate":
			outer, _ := object.Spec["template"].(map[string]any)
			configs[name], _ = outer["spec"].(map[string]any)
		}
	}

	return configs
}

// machineConfig does what the bootstrap provider does with a TalosConfig.
func machineConfig(t *testing.T, bundle *secrets.Bundle, spec map[string]any) ([]byte, error) {
	t.Helper()

	version := "v" + strings.TrimPrefix(fmt.Sprint(spec["talosVersion"]), "v")

	contract, err := config.ParseContractFromVersion(version)
	require.NoError(t, err)

	input, err := generate.NewInput("demo", "https://203.0.113.1:6443", "1.34.6",
		generate.WithVersionContract(contract), generate.WithSecretsBundle(bundle))
	require.NoError(t, err)

	role := machine.TypeWorker
	if spec["generateType"] == "controlplane" {
		role = machine.TypeControlPlane
	}

	base, err := input.Config(role)
	require.NoError(t, err)

	encoded, err := base.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	require.NoError(t, err)

	texts, _ := spec["strategicPatches"].([]any)
	patches := make([]configpatcher.Patch, 0, len(texts))

	for _, text := range texts {
		patch, err := configpatcher.LoadPatch([]byte(fmt.Sprint(text)))
		if err != nil {
			return nil, fmt.Errorf("patch %v: %w", text, err)
		}

		patches = append(patches, patch)
	}

	patched, err := configpatcher.Apply(configpatcher.WithBytes(encoded), patches)
	if err != nil {
		return nil, fmt.Errorf("failed to patch: %w", err)
	}

	return patched.Bytes() //nolint:wrapcheck // Shown by the caller.
}

// validate asks the talosctl of the Talos version of a config. It reports false when there is none.
func validate(t *testing.T, version string, content []byte) (string, bool) {
	t.Helper()

	minor := strings.Join(strings.Split("v"+strings.TrimPrefix(version, "v"), ".")[:2], ".")
	tool := filepath.Join(os.Getenv(chartTalosctlVariable), "talosctl-"+minor)

	_, err := os.Stat(tool)
	if err != nil {
		return "", false
	}

	path := filepath.Join(t.TempDir(), "machine.yaml")
	require.NoError(t, os.WriteFile(path, content, 0o600))

	output, err := exec.CommandContext(t.Context(), tool, "validate", "--mode", "cloud", "--config", path).CombinedOutput()
	if err != nil {
		return string(output), true
	}

	return "", true
}

func TestChart(t *testing.T) {
	runs, _ := strconv.Atoi(os.Getenv(chartRunsVariable))
	if runs == 0 {
		t.Skip("set " + chartRunsVariable)
	}

	_, err := os.Stat(filepath.Join(chartFolder(), "templates", "_inplace.tpl"))
	if err != nil {
		t.Skip("the chart cannot upgrade in place: " + err.Error())
	}

	first, err := strconv.ParseUint(os.Getenv(chartSeedVariable), 10, 64)
	if err != nil {
		first = uint64(time.Now().UnixNano() % 1_000_000)
	}

	bundle, err := secrets.NewBundle(secrets.NewClock(), config.TalosVersionCurrent)
	require.NoError(t, err)

	t.Logf("seeds from %d", first)

	for offset := range uint64(runs) {
		seed := first + offset

		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()

			checkChart(t, rand.New(rand.NewPCG(seed, 0)), bundle)
		})
	}
}

func checkChart(t *testing.T, random *rand.Rand, bundle *secrets.Bundle) {
	t.Helper()

	drawn := randomValues(random)
	encoded, err := yaml.Marshal(drawn.values)
	require.NoError(t, err)

	before, problem := render(t, drawn.values)
	if problem != "" {
		assert.Regexp(t, clearFailure, problem, "%s", encoded)
		assert.NotRegexp(t, unclearFailure, problem, "%s", encoded)
		assert.NotEmpty(t, drawn.mistake, "valid values fail: %s\n%s", problem, encoded)

		return
	}

	assert.Empty(t, drawn.mistake, "a mistake renders:\n%s", encoded)
	checkConfigs(t, bundle, before, encoded)

	same := drawn.values.copied()
	if what := leaveMachines(random, same); what != "" {
		after, problem := render(t, same)
		require.Empty(t, problem, "%s", encoded)
		requireSameMachines(t, before, after, what+"\n"+string(encoded))
	}

	// A template is never changed under its name: the controllers would not notice.
	changed := drawn.values.copied()
	randomChange(random, changed)

	after, _ := render(t, changed)
	for name, object := range after {
		if old, exists := before[name]; exists && strings.HasSuffix(object.Kind, "Template") {
			later, err := yaml.Marshal(changed)
			require.NoError(t, err)
			assert.Equal(t, old.Spec, object.Spec, "%s changed and kept its name\n%s\n---\n%s", name, encoded, later)
		}
	}
}

func checkConfigs(t *testing.T, bundle *secrets.Bundle, objects map[string]chartObject, values []byte) {
	t.Helper()

	configs := talosConfigs(t, objects)
	require.NotEmpty(t, configs)

	for name, spec := range configs {
		version := fmt.Sprint(spec["talosVersion"])
		if !fullTalos.MatchString(version) {
			continue
		}

		content, err := machineConfig(t, bundle, spec)
		if !assert.NoError(t, err, "%s\n%s", name, values) { //nolint:testifylint // The other configs are looked at too.
			continue
		}

		problem, _ := validate(t, version, content)
		assert.Empty(t, problem, "%s on Talos %s\n%s", name, version, values)
	}
}

func requireSameMachines(t *testing.T, before map[string]chartObject, after map[string]chartObject, what string) {
	t.Helper()

	for name, object := range before {
		switch {
		case strings.HasSuffix(object.Kind, "Template"):
			assert.Contains(t, after, name, what)
			assert.Equal(t, object.Spec, after[name].Spec, what)
		case object.Kind == "TalosControlPlane":
			delete(object.Spec, "replicas")
			delete(after[name].Spec, "replicas")
			assert.Equal(t, object.Spec, after[name].Spec, what)
		case object.Kind == "MachineDeployment":
			assert.Equal(t, object.Spec["template"], after[name].Spec["template"], what)
		}
	}
}
