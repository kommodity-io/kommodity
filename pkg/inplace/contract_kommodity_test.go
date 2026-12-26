package inplace_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta2"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// binaryVariable names the kommodity binary to test. Without it the contract tests are skipped.
	binaryVariable = "KOMMODITY_TEST_CONTRACT_BINARY"
	// logsVariable names a directory that keeps the logs of kommodity.
	logsVariable = "KOMMODITY_TEST_CONTRACT_LOGS"

	// databaseParameters are the defaults of kine without the shared cache, where a busy table is an error at once.
	databaseParameters = "?_journal_mode=WAL&_busy_timeout=30000&_synchronous=NORMAL&_txlock=immediate"

	startTimeout = 3 * time.Minute
	slowPoll     = 500 * time.Millisecond
)

// kommodity is a running kommodity with its own SQLite database.
type kommodity struct {
	t         *testing.T
	directory string
	logPath   string
	port      string
	env       []string
	client    ctrlclient.Client
	process   *exec.Cmd
	boots     int
}

func freePort(t *testing.T) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer func() { require.NoError(t, listener.Close()) }()

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	return port
}

// startKommodity runs the binary with the feature on or off. Kommodity serves its webhooks on port 9443, so there can
// be one at a time in a network namespace.
func startKommodity(t *testing.T, enabled bool) *kommodity {
	t.Helper()

	if os.Getenv(binaryVariable) == "" {
		t.Skipf("set %s to a kommodity binary, or run make run-inplace-contract-test", binaryVariable)
	}

	directory := t.TempDir()
	server := &kommodity{t: t, directory: directory, port: freePort(t), logPath: filepath.Join(directory, "kommodity.log")}

	if logs := os.Getenv(logsVariable); logs != "" {
		server.logPath = filepath.Join(logs, t.Name()+".log")
	}

	server.env = append(os.Environ(),
		"KOMMODITY_DB_URI=sqlite://"+filepath.Join(directory, "kommodity.db")+databaseParameters,
		"KOMMODITY_KINE_URI=unix://"+filepath.Join(directory, "kine.sock"),
		"KOMMODITY_PORT="+server.port,
		"KOMMODITY_API_SERVER_PORT="+freePort(t),
		"KOMMODITY_TALOS_PROXY_ENABLED=false",
		"KOMMODITY_INSECURE_DISABLE_AUTHENTICATION=true",
		"KOMMODITY_DEVELOPMENT_MODE=true",
		"KOMMODITY_INFRASTRUCTURE_PROVIDERS=hetzner",
		"LOG_LEVEL=info",
	)

	if enabled {
		server.env = append(server.env, "KOMMODITY_IN_PLACE_UPGRADES_ENABLED=true")
	}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, coordinationv1.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, controlplanev1.AddToScheme(scheme))
	require.NoError(t, bootstrapv1.AddToScheme(scheme))

	server.start()
	t.Cleanup(server.kill)

	client, err := ctrlclient.New(&rest.Config{Host: server.url(), QPS: -1}, ctrlclient.Options{Scheme: scheme})
	require.NoError(t, err)

	server.client = client

	return server
}

func (k *kommodity) url() string {
	return "http://127.0.0.1:" + k.port
}

func (k *kommodity) start() {
	k.t.Helper()

	log, err := os.OpenFile(k.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(k.t, err)

	k.boots++

	// Not the context of the test: it ends before the cleanup.
	k.process = exec.CommandContext(context.Background(), os.Getenv(binaryVariable)) //nolint:gosec // Set by the caller.
	k.process.Dir = k.directory
	k.process.Env = k.env
	k.process.Stdout = log
	k.process.Stderr = log
	require.NoError(k.t, k.process.Start())
	require.NoError(k.t, log.Close())

	deadline := time.Now().Add(startTimeout)

	for !k.ready() {
		require.True(k.t, time.Now().Before(deadline), "kommodity did not start, see %s", k.logPath)
		time.Sleep(slowPoll)
	}
}

// ready reports whether the controllers of the last boot run. They start last.
func (k *kommodity) ready() bool {
	log, err := os.ReadFile(k.logPath)
	if err != nil || bytes.Count(log, []byte("Starting workers")) < k.boots {
		return false
	}

	request, err := http.NewRequestWithContext(k.t.Context(), http.MethodGet, k.url()+"/readyz", nil)
	if err != nil {
		return false
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return false
	}

	_ = response.Body.Close()

	return response.StatusCode == http.StatusOK
}

// kill ends the process without giving it a chance to clean up.
func (k *kommodity) kill() {
	_ = k.process.Process.Kill()
	_ = k.process.Wait()
}

// eventually repeats a request until it works. Under load SQLite refuses some, and kommodity may be restarting.
// It does not stop the test, because the fake servers use it outside the goroutine of the test.
func (k *kommodity) eventually(t *testing.T, request func() error) {
	t.Helper()

	deadline := time.Now().Add(startTimeout)

	for {
		err := request()
		if err == nil || t.Context().Err() != nil {
			return
		}

		if time.Now().After(deadline) {
			assert.NoError(t, err)

			return
		}

		time.Sleep(slowPoll)
	}
}

func (k *kommodity) secret(t *testing.T, name string) *corev1.Secret {
	t.Helper()

	secret := &corev1.Secret{}

	k.eventually(t, func() error {
		return k.client.Get(t.Context(), ctrlclient.ObjectKey{Namespace: namespace, Name: name}, secret)
	})

	return secret
}

// talosAuthority reads the CA of the Talos API from the secrets CABPT generated for a cluster.
func (k *kommodity) talosAuthority(t *testing.T, cluster string) certificateAuthority {
	t.Helper()

	var bundle struct {
		Certs struct {
			OS struct {
				Crt string `yaml:"crt"`
				Key string `yaml:"key"`
			} `yaml:"os"`
		} `yaml:"certs"`
	}

	require.NoError(t, yaml.Unmarshal(k.secret(t, cluster+"-talos").Data["bundle"], &bundle))

	certificate, err := base64.StdEncoding.DecodeString(bundle.Certs.OS.Crt)
	require.NoError(t, err)

	key, err := base64.StdEncoding.DecodeString(bundle.Certs.OS.Key)
	require.NoError(t, err)

	return parseAuthority(t, certificate, key)
}

func (k *kommodity) kubernetesAuthority(t *testing.T, cluster string) certificateAuthority {
	t.Helper()

	data := k.secret(t, cluster+"-ca").Data

	return parseAuthority(t, data[secretKeyCrt], data[secretKeyKey])
}
