//nolint:cyclop,funcorder,lll,dupword,gosec // Tables of odd input.
package inplace_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/blang/semver/v4"
	"github.com/google/go-containerregistry/pkg/compression"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	bootstrapinplace "github.com/siderolabs/cluster-api-bootstrap-provider-talos/pkg/inplace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	// fuzzLayerLimit is the uncompressed size the scanned layers may have.
	fuzzLayerLimit = 1 << 20
	// fuzzMemory bounds what reading one layer may allocate. The largest part is the window of the decompressor.
	fuzzMemory = 64 << 20
	// fuzzPatience is far more than any input takes, also on a busy machine.
	fuzzPatience = 20 * time.Second

	fuzzInput = 1 << 20
	hookCalls = 200
)

// supportedKubernetes repeats the support matrix of the Talos documentation, so that a mistake in the rules or in the
// tables they use shows.
//
//nolint:gochecknoglobals // A constant table.
var supportedKubernetes = map[uint64][2]uint64{10: {28, 33}, 11: {29, 34}, 12: {30, 35}, 13: {31, 36}, 14: {32, 37}}

func FuzzCheckVersions(f *testing.F) {
	for _, seed := range [][4]string{
		{"v1.13.4", "v1.35.4", "v1.14.9", "v1.36.1"},
		{"v1.14.9", "v1.36.1", "v1.14.9", "v1.36.1"},
		{"v1.12.6", "v1.33.0", "v1.14.0", "v1.33.0"},
		{"v1.14.0-beta.1", "v1.33.0-rc.0", "v1.14.0", "v1.33.0"},
		{"1.14.0", "1.33.0", "v1.14.1+meta", "v1.33.1"},
		{"v2.0.0", "v1.99.0", "v2.1.0", "v1.100.0"},
		{"", "v", "vv1.2.3", "v1.02.3"},
		{"v1.14.18446744073709551615", "v1.33.0", "v1.14.99999999999999999999", "v1.33.0"},
	} {
		f.Add(seed[0], seed[1], seed[2], seed[3])
	}

	f.Fuzz(func(t *testing.T, talos string, kubernetes string, wantedTalos string, wantedKubernetes string) {
		current := inplace.Versions{Talos: talos, Kubernetes: kubernetes}
		target := inplace.Versions{Talos: wantedTalos, Kubernetes: wantedKubernetes}

		plan, err := inplace.CheckVersions(current, target)
		again, errAgain := inplace.CheckVersions(current, target)

		assert.Equal(t, plan, again)
		assert.Equal(t, err, errAgain)

		if err != nil {
			requireReason(t, err)
			assert.Zero(t, plan)

			return
		}

		oldOS, newOS := semverOf(t, talos), semverOf(t, wantedTalos)
		oldKubelet, newKubelet := semverOf(t, kubernetes), semverOf(t, wantedKubernetes)

		assert.Equal(t, !oldOS.EQ(newOS), plan.UpgradeTalos)
		assert.Equal(t, !oldKubelet.EQ(newKubelet), plan.UpgradeKubernetes)
		assert.True(t, newOS.GTE(oldOS) && newOS.Major == oldOS.Major && newOS.Minor <= oldOS.Minor+1)
		assert.True(t, newKubelet.GTE(oldKubelet) && newKubelet.Major == oldKubelet.Major &&
			newKubelet.Minor <= oldKubelet.Minor+1)

		// The pair on the way and the pair at the end.
		if plan.UpgradeTalos {
			requireSupported(t, newOS, oldKubelet)
		}

		if plan.UpgradeTalos || plan.UpgradeKubernetes {
			requireSupported(t, newOS, newKubelet)
		}
	})
}

func semverOf(t *testing.T, version string) semver.Version {
	t.Helper()

	parsed, err := semver.Parse(strings.TrimPrefix(version, "v"))
	require.NoError(t, err)

	return parsed
}

func requireSupported(t *testing.T, talos semver.Version, kubernetes semver.Version) {
	t.Helper()

	supported, known := supportedKubernetes[talos.Minor]
	require.True(t, talos.Major == 1 && known, "Talos %s", talos)
	require.True(t, kubernetes.Major == 1 && kubernetes.Minor >= supported[0] && kubernetes.Minor <= supported[1],
		"Kubernetes %s on Talos %s", kubernetes, talos)
}

func requireReason(t *testing.T, err error) {
	t.Helper()

	refused, isRefused := errors.AsType[*inplace.RefusedError](err)
	require.True(t, isRefused, "%v", err)
	require.NotEmpty(t, refused.Message)
}

var (
	digestReference = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	versionInTag    = regexp.MustCompile(`^v\d+\.\d+\.\d+(-(alpha|beta|rc)\.\d+)?$`)
	fuzzTag         = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,60}$`)
	fuzzFile        = regexp.MustCompile(`^[ -~]{1,90}$`)
)

func FuzzInstallerReference(f *testing.F) {
	schematic := testSchematic
	digest := "sha256:" + strings.Repeat("ab", 32)

	for _, image := range []string{
		"factory.talos.dev/hcloud-installer/" + schematic + ":v1.14.9",
		"factory.talos.dev/installer-secureboot/" + schematic + ":v1.14.9@" + digest,
		"ghcr.io/someone/installer:v1.14.9-custom2", "installer:v1.14.9-rc.1-custom", "localhost:5000/installer:v1.14.9",
		"localhost:5000/installer", "installer@" + digest, "installer:v1.14.90", "installer:v1.14.9@sha512:" +
			strings.Repeat("ab", 64), "factory.talos.dev/installer:v1.14.9", "INSTALLER:v1.14.9", ":", "", "a:b:c@d@e",
		strings.Repeat("a/", 200) + "b:v1.14.9",
	} {
		f.Add(image, "v1.14.9", schematic, false)
	}

	f.Add("installer:v1.14.9-rc.1-custom", "v1.14.9-rc.1", "", true)

	f.Fuzz(func(t *testing.T, image string, talos string, running string, allow bool) {
		parsed, err := inplace.ParseInstallerReference(image, talos)
		again, errAgain := inplace.ParseInstallerReference(image, talos)

		assert.Equal(t, parsed, again)
		assert.Equal(t, err, errAgain)

		if err != nil {
			requireReason(t, err)

			return
		}

		wanted := "v" + strings.TrimPrefix(talos, "v")
		assert.Equal(t, wanted, parsed.TalosVersion())
		assert.Regexp(t, versionInTag, parsed.TalosVersion())
		assert.True(t, parsed.Tag == wanted || strings.HasPrefix(parsed.Tag, wanted+"-"))
		assert.Contains(t, image, ":"+parsed.Tag, "the tag %q is not in %q", parsed.Tag, image)

		if parsed.Digest != "" {
			assert.Regexp(t, digestReference, parsed.Digest)
			assert.True(t, strings.HasSuffix(image, "@"+parsed.Digest))
		}

		repeated, err := inplace.ParseInstallerReference(parsed.String(), talos)
		require.NoError(t, err)
		assert.Equal(t, parsed, repeated)

		err = inplace.CheckSchematic(parsed, inplace.RunningSchematic{ID: running}, allow)
		if err != nil {
			requireReason(t, err)
		} else {
			assert.True(t, allow || parsed.Schematic == running || running == "")
		}

		err = inplace.CheckSchematic(parsed, inplace.RunningSchematic{ID: running, Extensions: []string{"iscsi"}}, allow)
		assert.Equal(t, allow || parsed.Schematic == running, err == nil)
	})
}

// The installer a machine configuration names, however it is written.
func FuzzWantedInstaller(f *testing.F) {
	image := "ghcr.io/someone/hcloud-installer/" + testSchematic + ":v1.14.9"
	document := "apiVersion: v1alpha1\nkind: UnattendedInstallConfig\ninstaller:\n  image: " + image + "\n"
	classic := "machine:\n  install:\n    image: " + image + "\n"

	f.Add("v1.14.9", classic, "", "/machine/install/image", []byte(`"`+image+`"`))
	f.Add("v1.14", document, classic, "/machine/install", []byte(`{"image":"`+image+`"}`))
	f.Add("v1.14.9", "", `[{"op":"add","path":"/machine/install","value":{"image":"`+image+`"}}]`, "/machine", []byte(`{}`))
	f.Add("", document+"---\n"+document, "a: &a [*a]", "", []byte(`null`))
	f.Add("v1.13", "a: &a [x,x,x]\nb: &b [*a,*a,*a]\nc: [*b,*b,*b]", "\x00", "/machine/install/image/x", []byte(`[[`))

	f.Fuzz(func(t *testing.T, talos string, data string, patch string, path string, value []byte) {
		config := bootstrapv1.TalosConfigSpec{TalosVersion: talos, Data: data, StrategicPatches: []string{patch},
			ConfigPatches: []bootstrapv1.ConfigPatches{{Op: "replace", Path: path, Value: apiextensionsv1.JSON{Raw: value}}}}

		installer, versions, err := inplace.WantedOf(config, newKube)
		again, versionsAgain, errAgain := inplace.WantedOf(config, newKube)

		assert.Equal(t, installer, again)
		assert.Equal(t, versions, versionsAgain)
		assert.Equal(t, err, errAgain)

		if err != nil {
			requireReason(t, err)

			return
		}

		assert.Equal(t, versions.Talos, installer.TalosVersion())
		assert.Regexp(t, versionInTag, versions.Talos)

		if versionInTag.MatchString(talos) {
			assert.Equal(t, talos, versions.Talos)
		}
	})
}

// allocated returns the bytes the process has allocated so far.
func allocated() uint64 {
	sample := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(sample)

	return sample[0].Value.Uint64()
}

// bounded runs a function and fails when it allocates or takes too much.
func bounded(t *testing.T, run func()) {
	t.Helper()

	before, began := allocated(), time.Now()

	run()

	assert.Less(t, allocated()-before, uint64(fuzzMemory), "allocated bytes")
	assert.Less(t, time.Since(began), fuzzPatience)
}

func FuzzKernelImage(f *testing.F) {
	setup := &testing.T{}
	valid := installerUKI(setup, hcloudCmdline)

	f.Add(valid)
	f.Add(valid[:len(valid)/2])
	f.Add(valid[:700])
	f.Add(ukiFile(setup, peSection{name: cmdlineSection, content: hcloudCmdline}))
	f.Add(ukiFile(setup, peSection{name: osReleaseSection, content: osRelease(testTalos)},
		peSection{name: cmdlineSection, content: hcloudCmdline + " talos.platform=metal"}))
	f.Add(ukiFile(setup, peSection{name: osReleaseSection, content: osRelease("latest")},
		peSection{name: cmdlineSection, content: strings.Repeat("a", 70_000)}))
	f.Add(withSection(valid, 0, math.MaxUint32, math.MaxUint32, math.MaxUint32))
	f.Add(withSection(valid, 2, 64<<10, 64<<10, 0))
	f.Add([]byte("MZ"))

	f.Fuzz(func(t *testing.T, content []byte) {
		var (
			platform, version string
			err               error
		)

		bounded(t, func() { platform, version, err = inplace.ReadKernelImage(bytes.NewReader(content)) })

		platformAgain, versionAgain, errAgain := inplace.ReadKernelImage(bytes.NewReader(content))
		assert.Equal(t, platform, platformAgain)
		assert.Equal(t, version, versionAgain)
		assert.Equal(t, err == nil, errAgain == nil)

		if err != nil {
			return
		}

		// What is accepted is written in the file.
		assert.Regexp(t, versionInTag, version)
		assert.Contains(t, string(content), version)
		assert.Contains(t, string(content), "talos.platform="+platform)
	})
}

// withSection overwrites the sizes and the offset of a section header.
func withSection(uki []byte, index int, virtual uint32, raw uint32, offset uint32) []byte {
	const (
		headers    = peSignatureOffset + 4 + 20
		headerSize = 40
	)

	changed := slices.Clone(uki)
	header := changed[headers+index*headerSize:]

	for position, value := range map[int]uint32{8: virtual, 16: raw, 20: offset} {
		header[position], header[position+1] = byte(value), byte(value>>8)
		header[position+2], header[position+3] = byte(value>>16), byte(value>>24)
	}

	return changed
}

func FuzzLayer(f *testing.F) {
	setup := &testing.T{}
	uki := installerUKI(setup, hcloudCmdline)
	bomb := make([]byte, 8*fuzzLayerLimit)

	for _, files := range []map[string][]byte{
		{amd64Kernel: uki}, {"./" + amd64Kernel: uki}, {"../" + amd64Kernel: uki}, {"/usr/bin/../install/amd64/vmlinuz.efi": uki},
		{"usr/bin/installer": bomb}, {amd64Kernel: bomb}, {},
	} {
		for _, option := range []tarball.LayerOption{
			tarball.WithCompression(compression.GZip), tarball.WithCompression(compression.None), zstdLayer(),
		} {
			compressed, err := layerOf(setup, files, option).Compressed()
			require.NoError(f, err)

			content := &bytes.Buffer{}
			_, err = content.ReadFrom(compressed)
			require.NoError(f, err)

			f.Add(content.Bytes())
			f.Add(content.Bytes()[:content.Len()/2])
		}
	}

	// A zstd frame that asks for a window of 2 GiB.
	f.Add([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0xa8, 0x01, 0x00, 0x00})

	f.Fuzz(func(t *testing.T, layer []byte) {
		if len(layer) > fuzzInput {
			return
		}

		var (
			version string
			found   bool
			err     error
		)

		bounded(t, func() { version, found, err = inplace.ScanArchive(layer, amd64Kernel, fuzzLayerLimit) })

		versionAgain, foundAgain, errAgain := inplace.ScanArchive(layer, amd64Kernel, fuzzLayerLimit)
		assert.Equal(t, version, versionAgain)
		assert.Equal(t, found, foundAgain)
		assert.Equal(t, err == nil, errAgain == nil)

		if found && err == nil {
			assert.Regexp(t, versionInTag, version)
		} else {
			assert.Empty(t, version)
		}
	})
}

// fuzzRegistry is shared by the inputs of one fuzz worker, which run one after the other.
type fuzzRegistry struct {
	once     sync.Once
	registry *testRegistry
}

func (r *fuzzRegistry) get(t *testing.T) *testRegistry {
	t.Helper()

	r.once.Do(func() { r.registry = newTestRegistry(&testing.T{}) })

	return r.registry
}

// Preflight only passes an installer whose content is of the wanted version and platform, whatever its names say.
func FuzzPreflight(f *testing.F) {
	f.Add(testTalos, testTalos, hcloudCmdline, amd64Kernel, "amd64", testSchematic, false)
	f.Add(testTalos, otherTalos, hcloudCmdline, amd64Kernel, "amd64", testSchematic, false)
	f.Add(testTalos+"-custom2", testTalos, metalCmdline, amd64Kernel, "amd64", testSchematic, true)
	f.Add(testTalos, testTalos+"-custom2", hcloudCmdline, arm64Kernel, "arm64", "", false)
	f.Add(testTalos, testTalos+"\nVERSION_ID="+otherTalos, "talos.platform=hcloud talos.platform=hcloud", amd64Kernel, "amd64", "", true)
	f.Add(testTalos, `"`+testTalos+`"`, "xtalos.platform=metal\ttalos.platform=hcloud", "./"+amd64Kernel, "amd64", "", true)

	shared := &fuzzRegistry{}
	number := 0

	f.Fuzz(func(
		t *testing.T, tag string, version string, cmdline string, file string, architecture string, schematic string, allow bool,
	) {
		if !fuzzTag.MatchString(tag) || !fuzzFile.MatchString(file) ||
			len(cmdline)+len(version) > 4096 {
			return
		}

		number++

		fake := shared.get(t)
		uki := ukiFile(t, peSection{name: osReleaseSection, content: osRelease(version)},
			peSection{name: cmdlineSection, content: cmdline})
		reference, digest := fake.pushTag(t, "fuzz-"+strconv.Itoa(number)+"/hcloud-installer/"+testSchematic, tag,
			imageOf(t, layerOf(t, map[string][]byte{file: uki})))

		inspector := newInspector(inplace.InspectorOptions{})
		request := inplace.PreflightRequest{
			InfrastructureKind: kindHCloudMachine, Architecture: architecture, InstallerImage: reference,
			TargetTalos: testTalos, Schematic: inplace.RunningSchematic{ID: schematic}, AllowSchematicChange: allow,
		}

		result, err := preflight(t, inspector, request)
		if err != nil {
			requireReason(t, err)

			return
		}

		_, unwrapped, _ := strings.Cut(osRelease(version), "VERSION_ID=")
		first, _, _ := strings.Cut(unwrapped, "\n")
		platforms := slices.DeleteFunc(strings.Fields(strings.TrimRight(cmdline, "\x00")), func(argument string) bool {
			return !strings.HasPrefix(argument, "talos.platform=")
		})

		assert.True(t, strings.HasPrefix(strings.Trim(strings.TrimSpace(first), `"'`), testTalos), "contains %q", first)
		require.NotEmpty(t, platforms)
		assert.Equal(t, []string{"talos.platform=hcloud"}, slices.Compact(platforms))
		assert.True(t, tag == testTalos || strings.HasPrefix(tag, testTalos+"-"))
		assert.True(t, allow || schematic == testSchematic || schematic == "")
		assert.True(t, strings.HasSuffix(result.PinnedReference, "@"+digest))
		assert.Equal(t, testTalos, result.Image.TalosVersion)
	})
}

func preflight(
	t *testing.T, inspector *inplace.InstallerInspector, request inplace.PreflightRequest,
) (inplace.PreflightResult, error) {
	t.Helper()

	deadline := time.Now().Add(fuzzPatience)

	for {
		result, err := inspector.Preflight(t.Context(), request)
		if !errors.Is(err, inplace.ErrInstallerPending) {
			return result, err //nolint:wrapcheck // The tests match the error as callers see it.
		}

		require.True(t, time.Now().Before(deadline), "the inspection never ends")
		time.Sleep(time.Millisecond)
	}
}

// Whatever a registry answers instead of a manifest and a layer, nothing passes and nothing hangs.
func FuzzRegistryAnswers(f *testing.F) {
	manifest := func(mediaType string, size int64) []byte {
		digest := "sha256:" + strings.Repeat("ab", 32)

		return fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json",`+
			`"digest":%q,"size":2},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}],`+
			`"manifests":[{"mediaType":%q,"digest":%q,"size":%d,"platform":{"os":"linux","architecture":"amd64"}}]}`,
			mediaType, digest, digest, size, mediaType, digest, size)
	}

	for _, mediaType := range []string{
		"application/vnd.oci.image.manifest.v1+json", "application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json", "application/vnd.docker.distribution.manifest.v1+json", "",
	} {
		for _, size := range []int64{0, 100, -1, math.MaxInt64} {
			f.Add(manifest(mediaType, size), mediaType, []byte("not a layer"), http.StatusOK)
		}
	}

	f.Add([]byte(`{}`), "application/vnd.oci.image.index.v1+json", []byte{}, http.StatusTooManyRequests)
	f.Add([]byte(strings.Repeat(`[`, 10_000)), "application/vnd.oci.image.manifest.v1+json", []byte{}, http.StatusOK)

	shared := &fuzzRegistry{}

	f.Fuzz(func(t *testing.T, manifest []byte, mediaType string, blob []byte, code int) {
		if code < http.StatusOK || code > http.StatusNetworkAuthenticationRequired ||
			code >= http.StatusMultipleChoices && code < http.StatusBadRequest || code == http.StatusRequestTimeout ||
			strings.ContainsAny(mediaType, "\r\n\x00") {
			return
		}

		fake := shared.get(t)
		fake.setIntercept(func(writer http.ResponseWriter, request *http.Request) {
			switch {
			case strings.HasSuffix(request.URL.Path, "/v2/"):
				writer.WriteHeader(http.StatusOK)
			case strings.Contains(request.URL.Path, "/manifests/"):
				writer.Header().Set("Content-Type", mediaType)
				writer.WriteHeader(code)
				_, _ = writer.Write(manifest)
			default:
				_, _ = writer.Write(blob)
			}
		})

		bounded(t, func() {
			_, err := preflight(t, newInspector(inplace.InspectorOptions{Timeout: 5 * time.Second}), inplace.PreflightRequest{
				InfrastructureKind: kindHCloudMachine, Architecture: "amd64", TargetTalos: testTalos,
				InstallerImage: fake.host + "/hcloud-installer/" + testSchematic + ":" + testTalos,
				Schematic:      inplace.RunningSchematic{ID: testSchematic},
			})
			assert.Error(t, err)
		})
	})
}

// recordedNode is a node that does at once what it is asked for.
type recordedNode struct {
	bootstrapinplace.NodeClient

	mutex     sync.Mutex
	running   string
	installed string
	boots     int
	installs  []string
	reboots   int
	applied   int
	silent    bool
}

func (n *recordedNode) Close() error { return nil }

func (n *recordedNode) Version(context.Context) (string, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	if n.silent {
		return "", errNodeSilent
	}

	return n.running, nil
}

func (n *recordedNode) BootID(context.Context) (string, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	if n.silent {
		return "", errNodeSilent
	}

	return "boot-" + strconv.Itoa(n.boots), nil
}

func (n *recordedNode) PlanConfig(context.Context, []byte) (bootstrapinplace.ConfigPlan, error) {
	return bootstrapinplace.ConfigPlan{}, nil
}

func (n *recordedNode) ApplyConfig(context.Context, []byte, bool) error {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	n.applied++

	return nil
}

func (n *recordedNode) Install(_ context.Context, image string) error {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	n.installs = append(n.installs, image)
	n.installed = tagOf(image)

	return nil
}

func (n *recordedNode) Reboot(context.Context) error {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	n.boots++
	n.reboots++

	if n.installed != "" {
		n.running, n.installed = n.installed, ""
	}

	return nil
}

type recordedDrainer struct {
	mutex    sync.Mutex
	cordoned bool
}

func (d *recordedDrainer) set(cordoned bool) {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	d.cordoned = cordoned
}

func (d *recordedDrainer) Drain(context.Context, types.NamespacedName, string) error {
	d.set(true)

	return nil
}

func (d *recordedDrainer) Uncordon(context.Context, types.NamespacedName, string) error {
	d.set(false)

	return nil
}

func (d *recordedDrainer) Ready(context.Context, types.NamespacedName, string, string) (bool, error) {
	return true, nil
}

func (d *recordedDrainer) Kubelet(context.Context, types.NamespacedName, string) (string, bool, error) {
	return newKube, true, nil
}

// The state an update keeps on the Machine is an annotation, which an older or newer kommodity or a user may have
// written. Whatever it says, the update ends upgraded or with a message, and does not install or reboot twice.
func FuzzUpgradeState(f *testing.F) {
	image := "ghcr.io/someone/hcloud-installer/" + testSchematic + ":" + testTalos

	for _, phase := range []string{
		"Installing", "Installed", "Rebooting", "Reconfiguring", "RolledBack", "", "Verifying", "installed",
	} {
		for _, boot := range []string{"boot-0", "boot-1", ""} {
			state, err := json.Marshal(map[string]string{"phase": phase, "image": image, "bootID": boot})
			require.NoError(f, err)

			f.Add(string(state), oldTalos)
			f.Add(string(state), testTalos)
			f.Add(strings.Replace(string(state), testTalos, otherTalos, 1), oldTalos)
		}
	}

	for _, state := range []string{
		"", "null", "{}", "[]", `"Installed"`, "{", `{"phase":1}`, `{"phase":"Installed","image":null,"bootID":{}}`,
		`{"phase":"Installed","version":2,"steps":[{"name":"install"}]}`, strings.Repeat("[", 20_000), "\x00\xff",
	} {
		f.Add(state, oldTalos)
		f.Add(state, testTalos)
	}

	for _, since := range []string{"2000-01-01T00:00:00Z", "1999-01-01T00:00:00Z", "9999-01-01T00:00:00Z", "", "now", "-1"} {
		f.Add(fmt.Sprintf(`{"phase":"Rebooting","image":%q,"bootID":"boot-0","since":%q}`, image, since), oldTalos)
	}

	f.Fuzz(func(t *testing.T, state string, running string) {
		if running != oldTalos && running != testTalos {
			return
		}

		first := finishUpdate(t, state, &recordedNode{running: running}, image)
		second := finishUpdate(t, state, &recordedNode{running: running}, image)
		assert.Equal(t, first, second)

		assert.LessOrEqual(t, first.installs, 1)
		assert.LessOrEqual(t, first.reboots, 1)
		assert.False(t, first.cordoned)

		if first.done {
			assert.Equal(t, testTalos, first.running)
			assert.False(t, first.stateLeft)
		} else {
			assert.NotEmpty(t, first.message)
			assert.Equal(t, running, first.running)
		}
	})
}

// A node that never answers is reported as failed when the state says that it was rebooted.
func FuzzSilentNode(f *testing.F) {
	for _, phase := range []string{"Rebooting", "Reconfiguring"} {
		for _, minutes := range []int64{0, 1, 14, 16, 600, 1 << 40} {
			f.Add(phase, minutes, "boot-0")
		}
	}

	image := "ghcr.io/someone/hcloud-installer/" + testSchematic + ":" + testTalos

	f.Fuzz(func(t *testing.T, phase string, minutes int64, bootID string) {
		if phase != "Rebooting" && phase != "Reconfiguring" || minutes < 0 || minutes > 1<<20 {
			return
		}

		// The clock of a bubble starts here.
		since := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(minutes) * time.Minute)
		state, err := json.Marshal(map[string]any{"phase": phase, "image": image, "bootID": bootID, "since": since})
		require.NoError(t, err)

		outcome := finishUpdate(t, string(state), &recordedNode{silent: true}, image)
		assert.Equal(t, runtimehooksv1.MachineUpdateStatusFailed, outcome.status)
		assert.Contains(t, outcome.message, "has not come back")
	})
}

type updateOutcome struct {
	status    runtimehooksv1.MachineUpdateStatus
	done      bool
	stateLeft bool
	cordoned  bool
	running   string
	message   string
	installs  int
	reboots   int
}

// finishUpdate calls the hook as Cluster API does, until it says that it is done or for hookCalls times.
func finishUpdate(t *testing.T, state string, node *recordedNode, image string) updateOutcome {
	t.Helper()

	outcome := updateOutcome{}

	synctest.Test(t, func(t *testing.T) {
		drainer := &recordedDrainer{}
		request, cluster := updateRequest(t, state, image)
		handler := bootstrapinplace.NewHandler(cluster, bootstrapinplace.Options{
			NodeDrainer: drainer,
			NodeClientFactory: func(context.Context, types.NamespacedName, []string) (bootstrapinplace.NodeClient, error) {
				return node, nil
			},
		})

		for range hookCalls {
			response := &runtimehooksv1.UpdateMachineResponse{}
			handler.DoUpdateMachine(t.Context(), request, response)
			synctest.Wait()

			outcome.message, outcome.status = response.Message, response.UpdateStatus
			if response.Status == runtimehooksv1.ResponseStatusSuccess && response.RetryAfterSeconds == 0 {
				outcome.done = true

				break
			}

			time.Sleep(time.Duration(max(response.RetryAfterSeconds, 1)) * time.Second)
		}

		live := &clusterv1.Machine{}
		require.NoError(t, cluster.Get(t.Context(), ctrlclient.ObjectKeyFromObject(&request.Desired.Machine), live))
		_, outcome.stateLeft = live.Annotations["bootstrap.cluster.x-k8s.io/in-place-upgrade"]
		outcome.cordoned, outcome.running = drainer.cordoned, node.running
		outcome.installs, outcome.reboots = len(node.installs), node.reboots
	})

	return outcome
}

func updateRequest(
	t *testing.T, state string, image string,
) (*runtimehooksv1.UpdateMachineRequest, ctrlclient.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, bootstrapv1.AddToScheme(scheme))

	config := talosConfig(testTalos, image)
	hash, err := bootstrapv1.InPlaceConfigHash(config, strings.TrimPrefix(newKube, "v"), "")
	require.NoError(t, err)

	secretName := dataSecretName
	machine := machineOn(workerMachine, nil, nil)
	machine.Spec.Version = newKube
	machine.Spec.Bootstrap.DataSecretName = &secretName
	machine.Annotations = map[string]string{"bootstrap.cluster.x-k8s.io/in-place-upgrade": state}

	cluster := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine, &corev1.Secret{
		Namespace: namespace, Name: dataSecretName,
		Annotations: map[string]string{bootstrapv1.InPlaceConfigHashAnnotation: hash},
		Data: map[string][]byte{"value": []byte("version: v1alpha1\nmachine:\n  type: worker\n  install:\n    image: " +
			image + "\ncluster:\n  controlPlane:\n    endpoint: https://10.0.0.1:6443\n")},
	}).Build()

	return &runtimehooksv1.UpdateMachineRequest{Desired: runtimehooksv1.UpdateMachineRequestObjects{
		Machine: *machine, BootstrapConfig: raw(t, "TalosConfig", bootstrapGroup, config, false),
	}}, cluster
}
