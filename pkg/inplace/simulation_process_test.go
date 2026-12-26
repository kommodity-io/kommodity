//nolint:cyclop,lll,wrapcheck,contextcheck,errchkjson,gochecknoglobals,loggercheck // Errors go to the clients under test as they are.
package inplace_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	_ "unsafe" // For go:linkname.

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/controller/index"
	"github.com/kommodity-io/kommodity/pkg/controller/reconciler"
	"github.com/kommodity-io/kommodity/pkg/controller/webhook"
	"github.com/kommodity-io/kommodity/pkg/inplace"
	"github.com/kommodity-io/kommodity/pkg/logging"
	"github.com/kommodity-io/kommodity/pkg/provider"
	_ "github.com/siderolabs/talos/pkg/machinery/client" // Its dial options are replaced below.
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/grpclog"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	capisetup "sigs.k8s.io/cluster-api/core/setup"
	"sigs.k8s.io/cluster-api/pkg/features"
	kubeindex "sigs.k8s.io/cluster-api/util/index"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// Every node has one address in the store. Each kommodity process sees it with its own number in the third octet, so
	// that a connection tells which process opened it.
	nodeNetwork = "198.18."
	storedNet   = nodeNetwork + "0."

	maxProcesses = 60

	containerRestart = 10 * time.Second

	workloadHost = "workload-%03d.simulation"

	registryDomain = ".registry.simulation"
)

var (
	errRefused = fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED)
	errReset   = fmt.Errorf("read tcp: %w", syscall.ECONNRESET)
	errNoRoute = errors.New("no such address in the simulation")
)

// talosDialOptions is what both Talos providers connect to nodes with. Talos has no public way to change it, and the
// providers none to pass their own.
//
//go:linkname talosDialOptions github.com/siderolabs/talos/pkg/machinery/client.defaultDialOptions
var talosDialOptions []grpc.DialOption

// informerNames is where client-go keeps the names of informers, which one operating system process may use only once.
// The processes of a simulation share it.
//
//go:linkname informerNames k8s.io/client-go/tools/cache.informerNameRegistry
var informerNames struct {
	sync.Mutex

	names map[string]*toolscache.InformerName
}

// informerNamesInUse keeps two simulations from starting a process at the same time.
var informerNamesInUse sync.Mutex //nolint:gochecknoglobals // For a global of client-go.

func forgetInformerNames() {
	informerNames.Lock()
	defer informerNames.Unlock()

	clear(informerNames.names)
}

// processes are the running kommodity processes of all simulations, by their number.
type processTable struct {
	mutex  sync.Mutex
	byID   map[int]*process
	worlds map[string]*world
}

//nolint:gochecknoglobals // The Talos client, client-go and go-containerregistry only have global hooks.
var (
	processes = &processTable{byID: map[int]*process{}, worlds: map[string]*world{}}

	simulationScheme = sync.OnceValue(func() *runtime.Scheme {
		scheme := runtime.NewScheme()
		must(clientgoscheme.AddToScheme(scheme))
		must(provider.AddAllProvidersToScheme(scheme))

		return scheme
	})

	// hookNetwork sends the traffic of the controllers to the simulations. Addresses outside of them stay reachable.
	hookNetwork = sync.OnceFunc(func() {
		talosDialOptions = []grpc.DialOption{grpc.WithContextDialer(processes.dialNode)}
		remote.DefaultTransport = registryTransport{real: remote.DefaultTransport}

		http.DefaultTransport = workloadTransport{real: http.DefaultTransport}

		must(features.MutableGates.SetFromMap(map[string]bool{string(features.InPlaceUpdates): true}))
		ctrl.SetLogger(simulationLogger())
		grpclog.SetLoggerV2(grpclog.NewLoggerV2(io.Discard, io.Discard, io.Discard))
	})
)

func (t *processTable) add(running *process) {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	for number := 1; number <= maxProcesses; number++ {
		if t.byID[number] == nil {
			t.byID[number] = running
			running.number = number

			return
		}
	}

	panic("too many simulated processes")
}

// removeAll frees the numbers of a simulation that is over. Before that, a connection of a killed process that is still
// trying would end up at the process of another simulation.
func (t *processTable) removeAll(simulation *world) {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	maps.DeleteFunc(t.byID, func(_ int, running *process) bool { return running.world == simulation })
	delete(t.worlds, simulation.id)
}

func (t *processTable) get(number int) *process {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	return t.byID[number]
}

func (t *processTable) dialNode(ctx context.Context, address string) (net.Conn, error) {
	var number, host, port int

	_, err := fmt.Sscanf(address, nodeNetwork+"%d.%d:%d", &number, &host, &port)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", errNoRoute, address)
	}

	running := t.get(number)
	if running == nil {
		return nil, errRefused
	}

	return running.dial(ctx, host)
}

// simulationLogger prints what the controllers log when SIMULATION_LOG has a verbosity.
var simulationLogger = sync.OnceValue(func() logr.Logger { //nolint:gochecknoglobals // Made once.
	verbosity, err := strconv.Atoi(os.Getenv(logVariable))
	if err != nil {
		return logr.Discard()
	}

	return funcr.New(func(prefix string, text string) {
		_, _ = fmt.Fprintln(os.Stderr, time.Now().Format(time.TimeOnly), prefix, text)
	}, funcr.Options{Verbosity: verbosity})
})

// registryTransport answers for the registries of the simulations.
type registryTransport struct{ real http.RoundTripper }

func (t registryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	name, simulated := strings.CutSuffix(request.URL.Hostname(), registryDomain)
	if !simulated {
		return t.real.RoundTrip(request)
	}

	processes.mutex.Lock()
	simulation := processes.worlds[name]
	processes.mutex.Unlock()

	if simulation == nil {
		return nil, errNoRoute
	}

	return simulation.registry(request)
}

// workloadTransport is what client-go uses for the server of storedKubeconfig, which has no TLS.
type workloadTransport struct{ real http.RoundTripper }

func (t workloadTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var number int

	_, err := fmt.Sscanf(request.URL.Hostname(), workloadHost, &number)
	if err != nil {
		return t.real.RoundTrip(request)
	}

	running := processes.get(number)
	if running == nil {
		return nil, errRefused
	}

	return running.workload(request)
}

// process is one running kommodity: its controllers, hooks and webhooks, wired as in pkg/controller.
type process struct {
	world  *world
	number int
	name   string
	cancel context.CancelFunc
	done   chan struct{}
	dead   atomic.Bool
	calls  atomic.Uint64

	mutex       sync.Mutex
	connections map[*nodeConnection]bool
	handlers    map[string]http.Handler
}

func (p *process) network() string { return fmt.Sprintf("%s%d.", nodeNetwork, p.number) }

// webhookRegistrar keeps the webhook handlers for the simulated API server instead of listening for them.
type webhookRegistrar struct{ process *process }

func (r webhookRegistrar) NeedLeaderElection() bool { return false }
func (r webhookRegistrar) Register(path string, hook http.Handler) {
	r.process.handlers[path] = hook
}

func (r webhookRegistrar) Start(ctx context.Context) error {
	<-ctx.Done()

	return nil
}
func (r webhookRegistrar) StartedChecker() healthz.Checker { return healthz.Ping }
func (r webhookRegistrar) WebhookMux() *http.ServeMux      { return http.NewServeMux() }

// startProcess starts a kommodity process and returns without waiting for its caches.
func (w *world) startProcess() *process {
	w.started++
	running := &process{
		world: w, name: fmt.Sprintf("kommodity-%d", w.started), done: make(chan struct{}),
		connections: map[*nodeConnection]bool{}, handlers: map[string]http.Handler{},
	}
	processes.add(running)

	ctx, cancel := context.WithCancel(logging.WithLogger(context.Background(), zap.NewNop()))
	running.cancel = cancel

	informerNamesInUse.Lock()
	forgetInformerNames()

	manager, err := running.wire(ctx)

	informerNamesInUse.Unlock()
	must(err)

	w.spawn(func() {
		err := manager.Start(ctx)

		close(running.done)

		if err == nil || ctx.Err() != nil {
			return
		}

		if !w.plan.Elects {
			w.failf(ruleSimulation, "%s stopped: %v", running.name, err)

			return
		}

		// A manager that lost its lease ends the process, and Kubernetes starts another one.
		w.logf("%s stops: %v", running.name, err)
		w.end(running)
		sleep(w.ctx, containerRestart)
		w.launchIfNone()
	})

	return running
}

//nolint:funlen // The parts of kommodity one after the other.
func (p *process) wire(ctx context.Context) (ctrl.Manager, error) {
	scheme := simulationScheme()
	skip, noTimeout := true, time.Duration(0)
	configuration := &rest.Config{
		Host: "http://" + p.name, Transport: managementAccess{process: p}, QPS: -1, UserAgent: "kommodity",
		ContentType: runtime.ContentTypeJSON,
	}

	manager, err := ctrl.NewManager(configuration, ctrl.Options{
		Scheme:                  scheme,
		Logger:                  logr.Discard(),
		Cache:                   cache.Options{Scheme: scheme},
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		GracefulShutdownTimeout: &noTimeout,
		Controller:              ctrlconfig.Controller{SkipNameValidation: &skip},
		MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
			return simulationMapper(), nil
		},
		Client: ctrlclient.Options{Scheme: scheme, Cache: &ctrlclient.CacheOptions{DisableFor: []ctrlclient.Object{
			&corev1.ConfigMap{}, &corev1.Secret{}, &corev1.Pod{}, &appsv1.Deployment{}, &appsv1.DaemonSet{},
		}}},
		WebhookServer:           webhookRegistrar{process: p},
		LeaderElection:          p.world.plan.Elects,
		LeaderElectionID:        "kommodity",
		LeaderElectionNamespace: namespace,
	})
	if err != nil {
		return nil, err
	}

	options := controller.Options{
		MaxConcurrentReconciles: 10,
		LogConstructor: func(request *reconcile.Request) logr.Logger {
			return simulationLogger().WithValues("request", request)
		},
	}

	err = kubeindex.AddDefaultIndexes(ctx, manager)
	if err != nil {
		return nil, err
	}

	clusterOptions := capisetup.ClusterCacheClientOptions("kommodity-clustercache", 0, 0)
	clusterOptions.Cache.DisableFor = append(clusterOptions.Cache.DisableFor, &appsv1.Deployment{})

	clusters, err := clustercache.SetupWithManager(ctx, manager, clustercache.Options{
		SecretClient: manager.GetClient(),
		Cache: clustercache.CacheOptions{Indexes: []clustercache.CacheOptionsIndex{
			clustercache.NodeProviderIDIndex, index.NodeNameIndex,
		}},
		Client: clusterOptions,
	}, options)
	if err != nil {
		return nil, err
	}

	err = webhook.SetupWebhooks(ctx, &manager, clusters)
	if err != nil {
		return nil, err
	}

	client := inplace.NewClient(inplace.Options{
		Client: manager.GetClient(), APIReader: manager.GetAPIReader(),
		Inspector: inplace.NewInstallerInspector(&config.InPlaceConfig{}, inplace.InspectorOptions{}),
	})

	for _, module := range []reconciler.Module{
		reconciler.NewCoreModule(reconciler.RemoteConnectionGracePeriod), reconciler.NewTalosModule(),
	} {
		err = module.Setup(ctx, reconciler.SetupDeps{
			Manager: manager, ClusterCache: clusters, Options: options, InPlace: client,
		})
		if err != nil {
			return nil, err
		}
	}

	err = (&inplace.MarkerReconciler{Client: manager.GetClient(), APIReader: manager.GetAPIReader()}).
		SetupWithManager(manager, options)
	if err != nil {
		return nil, err
	}

	return manager, (&inplace.PoolStrategyReconciler{Client: manager.GetClient()}).SetupWithManager(manager, options)
}

// kill ends a process at once: nothing it does from now on has an effect. It returns when its goroutines are gone.
func (p *process) kill() {
	p.dead.Store(true)

	p.mutex.Lock()
	open := p.connections
	p.connections = map[*nodeConnection]bool{}
	p.mutex.Unlock()

	for connection := range open {
		_ = connection.Close()
	}

	p.cancel()
	<-p.done
}

// managementAccess is the connection of a process to the API server of the management cluster.
type managementAccess struct{ process *process }

func (t managementAccess) RoundTrip(request *http.Request) (*http.Response, error) {
	running := t.process
	if running.dead.Load() {
		return nil, errRefused
	}

	parsed, err := parseRequest(request)
	if err != nil {
		return inProcess{handler: running.world.api}.RoundTrip(request)
	}

	call := running.calls.Add(1)
	running.world.checks.requested(running.name, parsed)
	fault := running.world.apiFault(running, call, parsed)

	if !sleep(request.Context(), fault.before) || running.dead.Load() {
		return nil, errReset
	}

	if fault.status != 0 {
		return refusal(request, fault.status), nil
	}

	if fault.lost {
		return nil, errReset
	}

	response, err := inProcess{handler: rewriting{
		handler: running.world.api, stored: storedNet, seen: running.network(), number: running.number,
	}}.RoundTrip(running.identify(request))
	if err != nil || parsed.verb == verbWatch {
		return response, err
	}

	if !sleep(request.Context(), fault.after) || running.dead.Load() || fault.answerLost {
		_ = response.Body.Close()

		return nil, errReset
	}

	return response, nil
}

func (p *process) identify(request *http.Request) *http.Request {
	ctx := context.WithValue(request.Context(), actorKey{}, p.name)
	ctx = context.WithValue(ctx, watchLagKey{}, func(resource string, version int64) time.Duration {
		return p.world.watchLag(p, resource, version)
	})

	return request.WithContext(ctx)
}

func refusal(request *http.Request, code int) *http.Response {
	reason := map[int]string{
		http.StatusConflict: "Conflict", http.StatusTooManyRequests: "TooManyRequests",
		http.StatusServiceUnavailable: "ServiceUnavailable", http.StatusGatewayTimeout: "Timeout",
	}[code]
	body, _ := json.Marshal(map[string]any{
		"kind": statusKind, "apiVersion": coreVersion, statusField: "Failure", "code": code, "reason": reason,
		"message": "simulated: " + http.StatusText(code),
	})

	return &http.Response{
		StatusCode: code, Status: http.StatusText(code), Header: http.Header{"Content-Type": []string{"application/json"}},
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Body: io.NopCloser(strings.NewReader(string(body))), Request: request,
	}
}

// rewriting shows each process its own addresses of the nodes and its own way to the workload cluster.
type rewriting struct {
	handler http.Handler
	stored  string
	seen    string
	number  int
}

func (h rewriting) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return
		}

		request.Body = io.NopCloser(strings.NewReader(strings.ReplaceAll(string(body), h.seen, h.stored)))
	}

	h.handler.ServeHTTP(rewritingWriter{ResponseWriter: writer, rules: h}, request)
}

type rewritingWriter struct {
	http.ResponseWriter

	rules rewriting
}

func (w rewritingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w rewritingWriter) Write(content []byte) (int, error) {
	text := strings.ReplaceAll(string(content), w.rules.stored, w.rules.seen)
	text = strings.ReplaceAll(text, storedKubeconfig(), kubeconfigFor(w.rules.number))

	_, err := w.ResponseWriter.Write([]byte(text))

	return len(content), err
}

// storedKubeconfig is the kubeconfig secret of all simulated clusters. The client certificate is only there because the
// control plane provider wants to rotate it.
var storedKubeconfig = sync.OnceValue(func() string { return kubeconfigFor(0) }) //nolint:gochecknoglobals // Made once.

func kubeconfigFor(number int) string {
	certificate, key := simulationClientCertificate()
	content := fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"c",`+
		`"clusters":[{"name":"c","cluster":{"server":%q}}],`+
		`"contexts":[{"name":"c","context":{"cluster":"c","user":"u"}}],`+
		`"users":[{"name":"u","user":{"client-certificate-data":%q,"client-key-data":%q}}]}`,
		"http://"+fmt.Sprintf(workloadHost, number),
		base64.StdEncoding.EncodeToString(certificate), base64.StdEncoding.EncodeToString(key))

	return base64.StdEncoding.EncodeToString([]byte(content))
}

// nodeConnection is a connection of a process to a node.
type nodeConnection struct {
	net.Conn

	process *process
	closed  sync.Once
}

func (c *nodeConnection) Close() error {
	var err error

	c.closed.Do(func() {
		c.process.mutex.Lock()
		delete(c.process.connections, c)
		c.process.mutex.Unlock()

		err = c.Conn.Close()
	})

	return err
}

func (p *process) dial(ctx context.Context, host int) (net.Conn, error) {
	if p.dead.Load() {
		return nil, errRefused
	}

	connection, err := p.world.connect(ctx, p, host)
	if err != nil {
		return nil, err
	}

	wrapped := &nodeConnection{Conn: connection, process: p}

	p.mutex.Lock()
	p.connections[wrapped] = true
	p.mutex.Unlock()

	if p.dead.Load() {
		_ = wrapped.Close()

		return nil, errRefused
	}

	return wrapped, nil
}
