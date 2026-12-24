// Package scripttest_test runs scripts/hetzner-upgrade-e2e.sh against a fake Hetzner API. The programs the script
// calls are stubs: links to this test binary, which acts as the program it is called as.
package scripttest_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kommodity-io/kommodity/pkg/test/fakehetzner"
	"github.com/kommodity-io/kommodity/pkg/test/helpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	secretToken = "s3cret-hetzner-token" //nolint:gosec // not a credential

	stateDirEnv = "STUB_STATE"
	// failEnv and hangEnv name the call that fails or hangs, as the stub logs it: program and first words.
	failEnv = "STUB_FAIL"
	hangEnv = "STUB_HANG"
	// faultEnv holds docker commands that the stub of the test runs before it fails or hangs, separated by commas. In
	// them RUN stands for the name of the kommodity container.
	faultEnv = "STUB_FAULT"

	containerRunning = "running"
	containerPaused  = "paused"
	containerExited  = "exited"
	// clustersDeleted is logged when kommodity was able to delete its clusters.
	clustersDeleted = "clusters deleted"

	testBinary  = "hetzner.test"
	kubectlName = "kubectl"
	serversKind = "servers"

	waitTimeout = 3 * time.Minute
	pollEvery   = 20 * time.Millisecond

	exitInterrupted = 130
	exitHangup      = 129
)

//nolint:gochecknoglobals // set once in TestMain
var projectTool string

func stubs() []string {
	return []string{"docker", "helm", kubectlName, "curl", "hcloud", "sleep", "uploader", "talosctl", testBinary}
}

func TestMain(m *testing.M) {
	name := filepath.Base(os.Args[0])
	if os.Getenv(stateDirEnv) != "" && slices.Contains(stubs(), name) {
		os.Exit(runStub(name, os.Args[1:]))
	}

	os.Exit(runTests(m))
}

// runTests builds the program that talks to the API once for all tests.
func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "hetzner-project")
	if err != nil {
		log.Fatal(err)
	}

	defer func() { _ = os.RemoveAll(dir) }()

	projectTool = filepath.Join(dir, "hetzner-project")

	//nolint:gosec,noctx // a fixed command that runs before any test
	output, err := exec.Command("go", "build", "-o", projectTool, "../cmd/hetzner-project").CombinedOutput()
	if err != nil {
		log.Printf("go build failed: %v: %s", err, output)

		return 1
	}

	return m.Run()
}

// runStub logs the call and does what the script relies on.
func runStub(name string, args []string) int {
	if name == "sleep" {
		time.Sleep(pollEvery)

		return 0
	}

	call := name + " " + strings.Join(args, " ")
	if os.Getenv("HCLOUD_TOKEN") != "" {
		call += " [token]"
	}

	appendLine("calls", call)
	act(name, args)

	hang := os.Getenv(hangEnv)
	if hang != "" && strings.HasPrefix(call, hang) {
		appendLine("calls", "hanging")
		time.Sleep(waitTimeout)
	}

	fail := os.Getenv(failEnv)
	if fail != "" && strings.Contains(call, fail) {
		return 1
	}

	return 0
}

// act does the part of the program's work that the script or the fake API can see.
func act(name string, args []string) {
	switch name {
	case "docker":
		stubDocker(args)
	case "hcloud":
		_, _ = fmt.Fprintln(os.Stdout, secretToken)
	case "curl":
		stubCurl(args)
	case "uploader":
		stubUploader(args)
	case kubectlName:
		stubKubectl()
	case testBinary:
		cluster := map[string]string{"caph-cluster-" + os.Getenv("E2E_RUN_ID") + "-s1": "owned"}
		for _, kind := range []string{"networks", "placement_groups", "load_balancers", serversKind} {
			add(kind, "a-"+kind, cluster)
		}

		for command := range strings.SplitSeq(os.Getenv(faultEnv), ",") {
			if command != "" {
				stubDocker(strings.Fields(strings.ReplaceAll(command, "RUN", os.Getenv("E2E_KOMMODITY_CONTAINER"))))
			}
		}
	}
}

// stubDocker keeps the state of each container in a file, and fails like docker when a command does not fit it.
func stubDocker(args []string) {
	name := args[len(args)-1]

	index := slices.Index(args, "--name")
	if index >= 0 {
		name = args[index+1]
	}

	state := containerState(name)

	step, changes := map[string]struct {
		from []string
		to   string
	}{
		"run":     {[]string{""}, containerRunning},
		"create":  {[]string{""}, containerExited},
		"start":   {[]string{containerRunning, containerExited}, containerRunning},
		"kill":    {[]string{containerRunning}, containerExited},
		"stop":    {[]string{containerRunning}, containerExited},
		"pause":   {[]string{containerRunning}, containerPaused},
		"unpause": {[]string{containerPaused}, containerRunning},
	}[args[0]]
	if changes {
		dockerNeeds(slices.Contains(step.from, state))
		_ = os.WriteFile(containerFile(name), []byte(step.to), 0o600)

		return
	}

	switch args[0] {
	case "container":
		dockerNeeds(state != "")
	case "logs":
		_, _ = fmt.Fprintln(os.Stdout, "kommodity log "+os.Getenv("STUB_LOG"))
	case "rm":
		for _, argument := range args[1:] {
			_ = os.Remove(containerFile(argument))
		}
	}
}

func dockerNeeds(condition bool) {
	if !condition {
		os.Exit(1)
	}
}

func containerFile(name string) string {
	return filepath.Join(os.Getenv(stateDirEnv), "container-"+name)
}

func containerState(name string) string {
	state, err := os.ReadFile(containerFile(name))
	if err != nil {
		return ""
	}

	return string(state)
}

// stubKubectl deletes the clusters if kommodity can work: it and its database run, and no second one is left.
func stubKubectl() {
	states := map[string]string{}

	files, _ := filepath.Glob(containerFile("*"))
	for _, file := range files {
		name := strings.TrimPrefix(filepath.Base(file), "container-")
		_, suffix, _ := strings.Cut(strings.TrimPrefix(name, "kommodity-e2e-"), "-")
		states[suffix] = containerState(name)
	}

	if maps.Equal(states, map[string]string{"": containerRunning, "postgres": containerRunning}) {
		appendLine("calls", clustersDeleted)
	}
}

// stubCurl answers readiness probes and gives every download the same wrong content.
func stubCurl(args []string) {
	index := slices.Index(args, "-o")
	if args[index+1] != os.DevNull {
		//nolint:gosec // the path is in the test's own directory
		_ = os.WriteFile(args[index+1], []byte("not what was asked for"), 0o600)
	}
}

func stubUploader(args []string) {
	if args[0] != "upload" {
		return
	}

	labels := map[string]string{}

	for pair := range strings.SplitSeq(args[slices.Index(args, "--labels")+1], ",") {
		key, value, _ := strings.Cut(pair, "=")
		labels[key] = value
	}

	add(serversKind, "upload", labels)
	add("images", labels["caph-image-name"], labels)
}

func add(kind string, name string, labels map[string]string) {
	resource := fakehetzner.Resource{Kind: kind, Name: name, Description: name, Labels: labels}
	if kind == "images" {
		resource.Type = "snapshot"
	}

	body, err := json.Marshal(resource)
	if err != nil {
		os.Exit(1)
	}

	//nolint:noctx,gosec // a stub that lives for one call to the fake API
	response, err := http.Post(os.Getenv("HCLOUD_ENDPOINT")+fakehetzner.AddPath, "", bytes.NewReader(body))
	if err != nil {
		os.Exit(1)
	}

	_ = response.Body.Close()
}

func appendLine(name string, line string) {
	path := filepath.Join(os.Getenv(stateDirEnv), name)

	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // in the test's directory
	if err != nil {
		os.Exit(1)
	}

	_, _ = file.WriteString(line + "\n")
	_ = file.Close()
}

// harness is one environment to run the script in.
type harness struct {
	api   *fakehetzner.API
	state string
	tmp   string
	env   []string
}

func newHarness(t *testing.T, extra ...string) *harness {
	t.Helper()

	test := &harness{api: fakehetzner.New(t), state: t.TempDir(), tmp: t.TempDir()}
	bin := t.TempDir()

	self, err := os.Executable()
	require.NoError(t, err)

	for _, name := range stubs() {
		require.NoError(t, os.Symlink(self, filepath.Join(bin, name)))
	}

	for _, pair := range os.Environ() {
		// Nothing of the developer's own Hetzner setup may reach the script.
		if !strings.HasPrefix(pair, "HCLOUD_") {
			test.env = append(test.env, pair)
		}
	}

	test.env = append(test.env,
		"PATH="+bin+":"+os.Getenv("PATH"),
		"TMPDIR="+test.tmp,
		"HCLOUD_ENDPOINT="+test.api.URL,
		"HCLOUD_TOKEN="+secretToken,
		"HCLOUD_UPLOAD_IMAGE="+filepath.Join(bin, "uploader"),
		"TALOSCTL="+filepath.Join(bin, "talosctl"),
		"E2E_PROJECT_TOOL="+projectTool,
		"E2E_TEST_BINARY="+filepath.Join(bin, testBinary),
		stateDirEnv+"="+test.state,
	)
	test.env = append(test.env, extra...)

	return test
}

func (h *harness) command(t *testing.T, output io.Writer, args ...string) *exec.Cmd {
	t.Helper()

	root, err := helpers.FindRepoRoot()
	require.NoError(t, err)

	//nolint:gosec // the script under test
	command := exec.CommandContext(t.Context(), filepath.Join(root, "scripts", "hetzner-upgrade-e2e.sh"), args...)
	command.Env = h.env
	command.Stdout = output
	command.Stderr = output

	return command
}

// run runs the script to its end and returns its exit code and output.
func (h *harness) run(t *testing.T, args ...string) (int, string) {
	t.Helper()

	var output bytes.Buffer

	command := h.command(t, &output, args...)
	_ = command.Run()

	h.assertTokenIsSecret(t, output.String())

	return command.ProcessState.ExitCode(), output.String()
}

func (h *harness) calls(t *testing.T) string {
	t.Helper()

	content, err := os.ReadFile(filepath.Join(h.state, "calls"))
	if os.IsNotExist(err) {
		return ""
	}

	require.NoError(t, err)

	return string(content)
}

// assertTokenIsSecret checks the output, all command lines and every file that is left.
func (h *harness) assertTokenIsSecret(t *testing.T, output string) {
	t.Helper()

	assert.NotContains(t, output, secretToken)
	assert.NotContains(t, h.calls(t), secretToken)

	for line := range strings.Lines(h.calls(t)) {
		if strings.HasPrefix(line, "docker") || strings.HasPrefix(line, kubectlName) {
			assert.NotContains(t, line, "[token]")
		}
	}

	require.NoError(t, filepath.WalkDir(h.tmp, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}

		content, err := os.ReadFile(path) //nolint:gosec // in the test's directory
		assert.NotContains(t, string(content), secretToken, path)

		return err //nolint:wrapcheck // a test
	}))
}

func (h *harness) assertCleanedUp(t *testing.T) {
	t.Helper()

	assert.Empty(t, h.api.Names())

	containers, err := filepath.Glob(filepath.Join(h.state, "container-*"))
	require.NoError(t, err)
	assert.Empty(t, containers)

	assert.Contains(t, h.calls(t), "uploader cleanup")
}

func TestRunCleansUpAfterSuccess(t *testing.T) {
	t.Parallel()

	test := newHarness(t)

	code, output := test.run(t, "run")

	require.Zero(t, code, output)
	assert.Contains(t, output, "Total about")
	assert.Contains(t, output, "the project is empty")
	test.assertCleanedUp(t)

	calls := test.calls(t)
	assert.Equal(t, 2, strings.Count(calls, "uploader upload"))
	assert.Contains(t, calls, "delete clusters.cluster.x-k8s.io --all")
	// kommodity must be gone before the servers are deleted, or it creates them again.
	assert.Less(t, strings.Index(calls, "docker rm"), strings.Index(calls, "uploader cleanup"))
	// The network goes only after the servers, in a later round.
	deleted := test.api.Deleted()
	assert.Less(t, slices.Index(deleted, "servers/a-servers"), slices.Index(deleted, "networks/a-networks"))
}

func TestRunCleansUpAfterFailures(t *testing.T) {
	t.Parallel()

	for name, call := range map[string]string{
		"postgres":        "docker run --detach --name kommodity-e2e-",
		"first upload":    "Talos v1.14.2",
		"second upload":   "Talos v1.14.9",
		"the test itself": testBinary,
		"cluster delete":  kubectlName,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			test := newHarness(t, failEnv+"="+call)

			code, output := test.run(t, "run")

			if name != "cluster delete" {
				assert.NotZero(t, code, output)
			}

			test.assertCleanedUp(t)
		})
	}
}

func TestRunCleansUpAfterSignals(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		hang   string
		signal syscall.Signal
		code   int
	}{
		"ctrl-c during an upload":  {"uploader upload", syscall.SIGINT, exitInterrupted},
		"ctrl-c during the test":   {testBinary, syscall.SIGINT, exitInterrupted},
		"terminal closed":          {testBinary, syscall.SIGHUP, exitHangup},
		"ctrl-c while cleaning up": {kubectlName, syscall.SIGINT, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			harness := newHarness(t, hangEnv+"="+test.hang)
			if test.hang == kubectlName {
				harness.env = append(harness.env, hangEnv+"=")
			}

			reader, writer, err := os.Pipe()
			require.NoError(t, err)

			command := harness.command(t, writer, "run")
			// Its own process group, as a shell gives it.
			command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			require.NoError(t, command.Start())
			require.NoError(t, writer.Close())

			marker := "hanging"
			if test.hang == kubectlName {
				marker = kubectlName
			}

			require.Eventually(t, func() bool {
				return strings.Contains(harness.calls(t), marker)
			}, waitTimeout, pollEvery)

			if test.signal == syscall.SIGHUP {
				require.NoError(t, reader.Close())
			} else {
				go func() { _, _ = io.Copy(io.Discard, reader) }()
			}

			// Twice, as an impatient person does, and to the whole group, as a terminal does.
			for range 2 {
				require.NoError(t, syscall.Kill(-command.Process.Pid, test.signal))
				time.Sleep(10 * pollEvery)
			}

			_ = command.Wait()

			assert.Equal(t, test.code, command.ProcessState.ExitCode())
			harness.assertCleanedUp(t)
			harness.assertTokenIsSecret(t, "")
		})
	}
}

func TestRunRefusesProjectInUse(t *testing.T) {
	t.Parallel()

	test := newHarness(t)
	test.api.Add(fakehetzner.Resource{Kind: serversKind, Name: "production"})

	code, output := test.run(t, "run")

	assert.NotZero(t, code)
	assert.Contains(t, output, "server production")
	assert.Equal(t, []string{"servers/production"}, test.api.Names())
	assert.Empty(t, test.api.Deleted())
	assert.Empty(t, test.calls(t), "nothing may be started or cleaned up")
}

func TestRunFailsLoudlyWhenSomethingIsLeft(t *testing.T) {
	t.Parallel()

	test := newHarness(t, hangEnv+"=hetzner.test")

	var output bytes.Buffer

	command := test.command(t, &output, "run")
	require.NoError(t, command.Start())
	require.Eventually(t, func() bool {
		return strings.Contains(test.calls(t), "hanging")
	}, waitTimeout, pollEvery)

	// Without a label of the run it is not the run's to delete.
	test.api.Add(fakehetzner.Resource{Kind: "volumes", Name: "unlabelled"})
	require.NoError(t, command.Process.Signal(syscall.SIGTERM))

	_ = command.Wait()

	assert.NotZero(t, command.ProcessState.ExitCode())
	assert.Contains(t, output.String(), "CLEANUP FAILED")
	assert.Contains(t, output.String(), "volume unlabelled")
	assert.Equal(t, []string{"volumes/unlabelled"}, test.api.Names())
}

func TestRunNeedsOneToken(t *testing.T) {
	t.Parallel()

	for name, env := range map[string][]string{
		"none": {"HCLOUD_TOKEN="},
		"both": {"HCLOUD_CONTEXT=e2e"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			test := newHarness(t, env...)

			code, output := test.run(t, "run")

			assert.NotZero(t, code)
			assert.Contains(t, output, "HCLOUD_CONTEXT")
			assert.Empty(t, test.calls(t))
		})
	}
}

func TestRunTakesTokenFromContext(t *testing.T) {
	t.Parallel()

	test := newHarness(t, "HCLOUD_TOKEN=", "HCLOUD_CONTEXT=e2e")

	code, output := test.run(t, "run")

	require.Zero(t, code, output)
	test.assertCleanedUp(t)
}

func TestRunRefusesWrongDownload(t *testing.T) {
	t.Parallel()

	test := newHarness(t, "HCLOUD_UPLOAD_IMAGE=")

	code, output := test.run(t, "run")

	assert.NotZero(t, code)
	assert.Contains(t, output, "checksum mismatch")
	assert.NotContains(t, test.calls(t), "docker run")
	assert.Empty(t, test.api.Deleted())
}

func TestRunDropsLogWithToken(t *testing.T) {
	t.Parallel()

	test := newHarness(t, "STUB_LOG="+secretToken)

	code, output := test.run(t, "run")

	require.Zero(t, code, output)
	assert.Contains(t, output, "it contained the API token")
}

func TestKeptRunTakesStepsUntilCleanup(t *testing.T) {
	t.Parallel()

	test := newHarness(t, "KEEP=1", "PROFILE=small")

	code, output := test.run(t, "run")
	require.Zero(t, code, output)
	assert.Contains(t, output, "KEPT")
	assert.NotEmpty(t, test.api.Names())

	runID := regexp.MustCompile(`e2e-\d+`).FindString(output)

	code, output = test.run(t, "step", "3", runID)
	require.Zero(t, code, output)
	assert.NotEmpty(t, test.api.Names())
	assert.Equal(t, 2, strings.Count(test.calls(t), "hetzner.test -test.v"))

	code, output = test.run(t, "cleanup", runID)
	require.Zero(t, code, output)
	test.assertCleanedUp(t)
}

func TestCleanupSparesOtherResources(t *testing.T) {
	t.Parallel()

	test := newHarness(t)
	test.api.Add(fakehetzner.Resource{Kind: serversKind, Name: "production"})
	test.api.Add(fakehetzner.Resource{
		Kind: "load_balancers", Name: "ours", Labels: map[string]string{"caph-cluster-e2e-1-b": "owned"},
	})

	code, output := test.run(t, "cleanup", "e2e-1")

	assert.NotZero(t, code)
	assert.Contains(t, output, "CLEANUP FAILED")
	assert.Equal(t, []string{"servers/production"}, test.api.Names())
	assert.NotContains(t, test.calls(t), "uploader cleanup")
}

func TestManualCheckNeedsNoKommodity(t *testing.T) {
	t.Parallel()

	test := newHarness(t)

	code, output := test.run(t, "manual")

	require.Zero(t, code, output)
	assert.Empty(t, test.api.Names())

	calls := test.calls(t)
	assert.Equal(t, 1, strings.Count(calls, "uploader upload"))
	assert.Contains(t, calls, "Talos v1.13.14")
	assert.Contains(t, calls, "TestHetznerManualCheck")
	assert.NotContains(t, calls, "docker run")
	assert.NotContains(t, calls, kubectlName)
}

func TestEstimateCreatesNothing(t *testing.T) {
	t.Parallel()

	test := newHarness(t, "STEPS=1 3")

	code, output := test.run(t, "estimate")

	require.Zero(t, code, output)
	assert.Contains(t, output, "cluster a (rows 1, 3)")
	assert.NotContains(t, output, "cluster b")
	assert.Empty(t, test.calls(t))
}

func TestRunStopsWhenServerTypeIsSoldOut(t *testing.T) {
	t.Parallel()

	test := newHarness(t, "SERVER_TYPE=sold-out")

	code, output := test.run(t, "run")

	assert.NotZero(t, code)
	assert.Contains(t, output, "sold out")
	assert.Empty(t, test.calls(t))
}

func TestSmokeUpgradesOneSmallCluster(t *testing.T) {
	t.Parallel()

	test := newHarness(t, "PROFILE=full")

	code, output := test.run(t, "smoke")

	require.Zero(t, code, output)
	assert.Contains(t, output, "smoke test")
	assert.Contains(t, output, "2 x cpx22, 1 load balancer")
	test.assertCleanedUp(t)

	calls := test.calls(t)
	assert.Contains(t, calls, "-test.run ^TestHetznerSmoke$")
	assert.Contains(t, calls, clustersDeleted)
	assert.NotContains(t, calls, "docker create")
}

func TestSoakPrintsCostAndSeedFirst(t *testing.T) {
	t.Parallel()

	test := newHarness(t, "SOAK_SEED=42", "SOAK_MINUTES=90")

	code, output := test.run(t, "soak")

	require.Zero(t, code, output)
	assert.Contains(t, output, "soak cluster 2")
	assert.Less(t, strings.Index(output, "Total about"), strings.Index(output, "SOAK_SEED=42"))
	test.assertCleanedUp(t)

	calls := test.calls(t)
	assert.Equal(t, 1, strings.Count(calls, "uploader upload"))
	assert.Contains(t, calls, "-test.run ^TestHetznerSoak$ -test.timeout 330m")
	assert.Contains(t, calls, clustersDeleted)
}

func TestSoakRefusesBadSettings(t *testing.T) {
	t.Parallel()

	for _, setting := range []string{"SOAK_SEED=abc", "SOAK_MINUTES=0", "SOAK_MINUTES=2h", "PROFILE=huge"} {
		test := newHarness(t, setting)

		code, output := test.run(t, "soak")

		assert.NotZero(t, code, setting)
		assert.Contains(t, output, "must be", setting)
		assert.Empty(t, test.calls(t), setting)
	}
}

// TestSoakCleansUpInTheMiddleOfAFault ends the soak while something is broken. kommodity has to be able to delete the
// clusters itself afterwards, and nothing may be left.
func TestSoakCleansUpInTheMiddleOfAFault(t *testing.T) {
	t.Parallel()

	for name, fault := range map[string]string{
		"postgres is paused":            "pause RUN-postgres",
		"postgres is paused, no server": "pause RUN-postgres,kill RUN",
		"kommodity is stopped":          "stop RUN",
		"second kommodity runs":         "start RUN-second",
		"only the second one runs":      "start RUN-second,kill RUN",
	} {
		for _, interrupted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, interrupted %t", name, interrupted), func(t *testing.T) {
				t.Parallel()

				how := failEnv
				if interrupted {
					how = hangEnv
				}

				test := newHarness(t, faultEnv+"="+fault, how+"="+testBinary)

				var output bytes.Buffer

				command := test.command(t, &output, "soak")
				require.NoError(t, command.Start())

				if interrupted {
					require.Eventually(t, func() bool {
						return strings.Contains(test.calls(t), "hanging")
					}, waitTimeout, pollEvery)
					require.NoError(t, command.Process.Signal(syscall.SIGINT))
				}

				_ = command.Wait()

				assert.NotZero(t, command.ProcessState.ExitCode())
				assert.Contains(t, test.calls(t), clustersDeleted)
				test.assertCleanedUp(t)
				test.assertTokenIsSecret(t, output.String())
			})
		}
	}
}
