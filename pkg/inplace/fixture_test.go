package inplace_test

import (
	"archive/tar"
	"bytes"
	"debug/pe"
	"encoding/binary"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/compression"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/stretchr/testify/require"
)

const (
	amd64Kernel = "usr/install/amd64/vmlinuz.efi"
	arm64Kernel = "usr/install/arm64/vmlinuz.efi"

	platformHCloud = "hcloud"
	platformMetal  = "metal"

	hcloudCmdline = "talos.platform=hcloud console=tty0 pti=on"
	metalCmdline  = "talos.platform=metal console=tty0 pti=on"

	cmdlineSection   = ".cmdline"
	osReleaseSection = ".osrel"

	peSectionAlignment = 512
	peSignatureOffset  = 0x80

	waitFor = 10 * time.Second
	poll    = 5 * time.Millisecond
)

type peSection struct {
	name    string
	content string
}

// ukiFile builds a PE file with a DOS header, a COFF header and the given sections, padded like a Talos UKI.
func ukiFile(t *testing.T, sections ...peSection) []byte {
	t.Helper()

	header := &bytes.Buffer{}
	header.WriteString("MZ")
	header.Write(make([]byte, 0x3c-header.Len()))
	require.NoError(t, binary.Write(header, binary.LittleEndian, uint32(peSignatureOffset)))
	header.Write(make([]byte, peSignatureOffset-header.Len()))
	header.WriteString("PE\x00\x00")
	require.NoError(t, binary.Write(header, binary.LittleEndian, pe.FileHeader{
		Machine:          pe.IMAGE_FILE_MACHINE_AMD64,
		NumberOfSections: uint16(len(sections)), //nolint:gosec // A handful of sections.
	}))

	body := &bytes.Buffer{}
	bodyOffset := 4 * peSectionAlignment

	for _, section := range sections {
		size := (len(section.content) + peSectionAlignment - 1) / peSectionAlignment * peSectionAlignment
		entry := pe.SectionHeader32{
			VirtualSize:      uint32(len(section.content)),    //nolint:gosec // Small fixture.
			SizeOfRawData:    uint32(size),                    //nolint:gosec // Small fixture.
			PointerToRawData: uint32(bodyOffset + body.Len()), //nolint:gosec // Small fixture.
		}
		copy(entry.Name[:], section.name)
		require.NoError(t, binary.Write(header, binary.LittleEndian, entry))
		body.WriteString(section.content)
		body.Write(make([]byte, size-len(section.content)))
	}

	header.Write(make([]byte, bodyOffset-header.Len()))

	return append(header.Bytes(), body.Bytes()...)
}

// installerUKI builds a kernel image with the command line after a large section, and a second boot profile.
func installerUKI(t *testing.T, cmdline string) []byte {
	t.Helper()

	return versionedUKI(t, cmdline, testTalos)
}

// versionedUKI is installerUKI for another Talos version.
func versionedUKI(t *testing.T, cmdline string, version string) []byte {
	t.Helper()

	return ukiFile(t,
		peSection{name: osReleaseSection, content: osRelease(version)},
		peSection{name: ".linux", content: strings.Repeat("kernel", 40_000)},
		peSection{name: cmdlineSection, content: cmdline},
		peSection{name: ".profile", content: "ID=reset"},
		peSection{name: cmdlineSection, content: "talos.platform=metal talos.experimental.wipe=system"},
	)
}

// osRelease has the form Talos 1.12 to 1.15 write.
func osRelease(version string) string {
	return "NAME=\"Talos\"\nID=talos\nVERSION_ID=" + version + "\nPRETTY_NAME=\"Talos (" + version + ")\"\n"
}

func layerOf(t *testing.T, files map[string][]byte, options ...tarball.LayerOption) v1.Layer {
	t.Helper()

	archive := &bytes.Buffer{}
	writer := tar.NewWriter(archive)

	for file, content := range files {
		require.NoError(t, writer.WriteHeader(&tar.Header{
			Name: file, Typeflag: tar.TypeReg, Size: int64(len(content)), Mode: 0o600,
		}))

		_, err := writer.Write(content)
		require.NoError(t, err)
	}

	require.NoError(t, writer.Close())

	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(archive.Bytes())), nil
	}, options...)
	require.NoError(t, err)

	return layer
}

func imageOf(t *testing.T, layers ...v1.Layer) v1.Image {
	t.Helper()

	image, err := mutate.AppendLayers(empty.Image, layers...)
	require.NoError(t, err)

	return image
}

// installerImage mimics a factory installer: the installer binary below the boot assets.
func installerImage(t *testing.T, kernel string, uki []byte) v1.Image {
	t.Helper()

	return imageOf(t,
		layerOf(t, map[string][]byte{"usr/bin/installer": []byte("binary")}),
		layerOf(t, map[string][]byte{kernel: uki, "usr/install/amd64/systemd-boot.efi": []byte("boot")}),
	)
}

// testRegistry is an in-process registry that counts blob downloads and can change responses.
type testRegistry struct {
	host      string
	downloads atomic.Int32
	intercept atomic.Pointer[http.HandlerFunc]
}

func newTestRegistry(t *testing.T) *testRegistry {
	t.Helper()

	fake := &testRegistry{}
	backend := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/blobs/") {
			fake.downloads.Add(1)
		}

		if intercept := fake.intercept.Load(); intercept != nil {
			(*intercept)(writer, request)

			return
		}

		backend.ServeHTTP(writer, request)
	}))

	t.Cleanup(server.Close)

	fake.host = strings.TrimPrefix(server.URL, "http://")

	return fake
}

func (r *testRegistry) setIntercept(handler http.HandlerFunc) {
	if handler == nil {
		r.intercept.Store(nil)

		return
	}

	r.intercept.Store(&handler)
}

// push uploads an image or index and returns its reference and digest.
func (r *testRegistry) push(t *testing.T, repository string, content remote.Taggable) (string, string) {
	t.Helper()

	return r.pushTag(t, repository, testTalos, content)
}

func (r *testRegistry) pushTag(
	t *testing.T,
	repository string,
	imageTag string,
	content remote.Taggable,
) (string, string) {
	t.Helper()

	image := r.host + "/" + repository + ":" + imageTag

	tag, err := name.NewTag(image)
	require.NoError(t, err)

	switch content := content.(type) {
	case v1.ImageIndex:
		require.NoError(t, remote.WriteIndex(tag, content))
	case v1.Image:
		require.NoError(t, remote.Write(tag, content))
	default:
		require.Fail(t, "unsupported content")
	}

	descriptor, err := remote.Head(tag)
	require.NoError(t, err)

	return image, descriptor.Digest.String()
}

func newInspector(options inplace.InspectorOptions) *inplace.InstallerInspector {
	return inplace.NewInstallerInspector(&config.InPlaceConfig{}, options)
}

func parse(t *testing.T, image string) inplace.InstallerReference {
	t.Helper()

	parsed, err := inplace.ParseInstallerReference(image, testTalos)
	require.NoError(t, err)

	return parsed
}

// inspect asks until the background inspection has an answer.
func inspect(
	t *testing.T,
	inspector *inplace.InstallerInspector,
	image string,
	architecture string,
) (inplace.InstallerImage, error) {
	t.Helper()

	var (
		result inplace.InstallerImage
		err    error
	)

	installer := parse(t, image)

	require.Eventually(t, func() bool {
		result, err = inspector.Inspect(t.Context(), installer, architecture)

		return !isPending(err)
	}, waitFor, poll)

	return result, err //nolint:wrapcheck // The tests match the error as callers see it.
}

func zstdLayer() tarball.LayerOption {
	return tarball.WithCompression(compression.ZStd)
}

// loginProxy serves another registry behind basic authentication.
type loginProxy struct {
	host     string
	username string
	password string
}

func newProxy(t *testing.T, backend *testRegistry) *loginProxy {
	t.Helper()

	login := &loginProxy{}
	forward := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: backend.host})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		username, password, given := request.BasicAuth()
		if !given || username != login.username || password != login.password {
			writer.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			writer.WriteHeader(http.StatusUnauthorized)

			return
		}

		forward.ServeHTTP(writer, request)
	}))

	t.Cleanup(server.Close)

	login.host = strings.TrimPrefix(server.URL, "http://")

	return login
}

func (p *loginProxy) requireLogin(username string, password string) string {
	p.username, p.password = username, password

	return p.host
}
