//nolint:cyclop,funcorder,lll,wrapcheck,contextcheck,staticcheck,funlen,varnamelen // The handlers answer with gRPC errors as they are. Old nodes use deprecated calls.
package inplace_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/blang/semver/v4"
	cosiv1alpha1 "github.com/cosi-project/runtime/api/v1alpha1"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	cosiserver "github.com/cosi-project/runtime/pkg/state/protobuf/server"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/resources/k8s"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	connectionBuffer = 64 << 10

	// What the installers of a simulation do.
	flavourGood     = "good"
	flavourBroken   = "broken"
	flavourRollback = "rollback"
	flavourPanic    = "panic"
	flavourRenaming = "renaming"
	flavourMetal    = "metal"
	flavourOther    = "other-version"

	// Talos 1.12 has no lifecycle service, 1.14.0 to 1.14.5 log nothing about an upgrade.
	firstWithLifecycle = "v1.13.0"
	firstWithDocuments = "v1.14.0"
	firstWithNewLog    = "v1.14.6"
	// From this one no boot loader falls back from a kernel it cannot load.
	firstWithoutFallback = "v1.14.9"
)

// installer is an image in the registry of a simulation.
type installer struct {
	version string
	flavour string
}

// nodeAction is something that happened on a node.
type nodeAction struct {
	node *simulatedNode
	what string
	// version is the Talos version of an installer or a boot, or the version of a kubelet.
	version string
	// by is the process that asked for it, empty when it was not kommodity.
	by string
}

const (
	actionInstall      = "install"
	actionInstalled    = "installed"
	actionInstallFails = "install failed"
	actionReboot       = "reboot"
	actionBooted       = "booted"
	actionRollback     = "rolled back"
	actionLost         = "never comes back"
	actionKubelet      = "kubelet"
	actionReady        = "ready"
	actionLeaves       = "leaves etcd"
	actionDeleted      = "server deleted"
)

// simulatedNode is a server that runs Talos. Its API is served over gRPC with TLS, so the providers use their real
// clients, and time passes for everything it does.
type simulatedNode struct {
	machineapi.UnimplementedMachineServiceServer

	world        *world
	host         int
	server       string
	providerID   string
	controlPlane bool
	schematic    string
	resources    state.State

	mutex    sync.Mutex
	api      *grpc.Server
	listener *bufconn.Listener
	hostname string
	gone     bool
	up       bool
	ready    bool
	// broken makes the kubelet stay away after the next boots.
	boots      int
	talos      string
	kubernetes string
	// configured is the Kubernetes version in the machine configuration.
	configured string
	rebootKey  string
	pending    *installer
	pendingRef string
	lastImage  string
	installing bool
	stopping   bool
	lost       bool
	dmesg      []string
	// serviceLog is the log of machined, where only Talos 1.14.0 to 1.14.5 write about an upgrade.
	serviceLog []string
	renderings int
	// apiServer is the version of the kube-apiserver that runs on the node, empty while none does.
	apiServer string
	etcdData  bool
	learner   bool
	member    bool
	healthy   bool
}

func versionBelow(version string, limit string) bool {
	return semver.MustParse(strings.TrimPrefix(version, "v")).LT(semver.MustParse(strings.TrimPrefix(limit, "v")))
}

func (n *simulatedNode) bootID() string { return fmt.Sprintf("boot-%03d-%04d", n.host, n.boots) }

// simulationAuthority is the CA of the Talos API and the certificate all simulated nodes serve with.
type simulationAuthority struct {
	bundle      []byte
	certificate *tls.Certificate
	created     time.Time
}

func pemPair(template *x509.Certificate, authority certificateAuthority) ([]byte, *ecdsa.PrivateKey) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)

	parent, signer := authority.certificate, authority.key
	if parent == nil {
		parent, signer = template, key
	}

	signed, err := x509.CreateCertificate(rand.Reader, template, parent, key.Public(), signer)
	must(err)

	return signed, key
}

// nodeCertificate is valid for every address that any process can see a node under.
func nodeCertificate(authority certificateAuthority) *tls.Certificate {
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "node"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	for process := range maxProcesses + 1 {
		for host := range maxHosts {
			template.IPAddresses = append(template.IPAddresses,
				net.ParseIP(fmt.Sprintf("%s%d.%d", nodeNetwork, process, host+1)))
		}
	}

	signed, key := pemPair(template, authority)

	return &tls.Certificate{Certificate: [][]byte{signed}, PrivateKey: key}
}

//nolint:gochecknoglobals // Made once, as it takes a while.
var simulationClientCertificate = sync.OnceValues(func() ([]byte, []byte) {
	signed, key := pemPair(&x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "admin"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
	}, certificateAuthority{})

	encoded, err := x509.MarshalECPrivateKey(key)
	must(err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signed}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encoded})
})

// boot starts the API of the node and, some time later, its kubelet. The caller holds no lock.
func (n *simulatedNode) boot() {
	n.mutex.Lock()

	if n.gone {
		n.mutex.Unlock()

		return
	}

	n.boots++
	n.stopping = false
	n.up, n.ready, n.healthy, n.apiServer = true, false, false, ""
	n.dmesg, n.serviceLog = []string{"machined starting"}, []string{"INFO machined starting"}
	n.resources = state.WrapCore(namespaced.NewState(inmem.Build))

	extension := talosruntime.NewExtensionStatus(talosruntime.NamespaceName, "0")
	extension.TypedSpec().Metadata.Name = "schematic"
	extension.TypedSpec().Metadata.Version = n.schematic
	must(n.resources.Create(context.Background(), extension))

	n.listener = bufconn.Listen(connectionBuffer)
	n.api = grpc.NewServer(
		grpc.Creds(credentials.NewServerTLSFromCert(n.world.authority.certificate)),
		grpc.UnaryInterceptor(n.interceptUnary),
		grpc.StreamInterceptor(n.interceptStream),
	)
	machineapi.RegisterMachineServiceServer(n.api, n)

	if !versionBelow(n.talos, firstWithLifecycle) {
		machineapi.RegisterImageServiceServer(n.api, simulatedImages{node: n})
		machineapi.RegisterLifecycleServiceServer(n.api, simulatedLifecycle{node: n})
	}

	cosiv1alpha1.RegisterStateServer(n.api, cosiserver.NewState(n.resources))

	server, listener, boots := n.api, n.listener, n.boots
	n.mutex.Unlock()

	n.world.spawn(func() { _ = server.Serve(listener) })

	n.world.spawn(func() {
		if !n.world.pause("etcd", 5*time.Second, 30*time.Second) {
			return
		}

		n.joinEtcd(boots)

		if !n.world.pause("kubelet", 5*time.Second, 60*time.Second) {
			return
		}

		n.startKubelet(boots)
	})
}

func (n *simulatedNode) joinEtcd(boots int) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	if !n.controlPlane || n.boots != boots || !n.up {
		return
	}

	if !n.member {
		if !n.world.bootstrapped() {
			return
		}

		n.learner = slices.ContainsFunc(n.world.allNodesBut(n), (*simulatedNode).isMember)
		if n.learner {
			n.world.spawn(n.awaitPromotion)
		}
	}

	n.member, n.etcdData, n.healthy = true, true, true
}

func (n *simulatedNode) isMember() bool {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	return n.member
}

// awaitPromotion lets a new member vote once it has caught up. It runs a healthy etcd service before that as well.
func (n *simulatedNode) awaitPromotion() {
	for n.world.pause("learner", 2*time.Second, 90*time.Second) {
		n.mutex.Lock()

		promoted := !n.learner || !n.member
		if n.up && n.healthy {
			n.learner, promoted = false, true
		}

		n.mutex.Unlock()

		if promoted {
			return
		}
	}
}

// startKubelet makes the kubelet run what the configuration says and report it.
func (n *simulatedNode) startKubelet(boots int) {
	n.mutex.Lock()

	if n.boots != boots || !n.up {
		n.mutex.Unlock()

		return
	}

	changed := n.kubernetes != n.configured
	n.kubernetes = n.configured
	n.ready = true
	version := n.kubernetes
	n.mutex.Unlock()

	if n.controlPlane {
		n.renderControlPlane()
	}

	n.report(true)

	if changed {
		n.world.happened(nodeAction{node: n, what: actionKubelet, version: version})
	}

	n.world.happened(nodeAction{node: n, what: actionReady, version: version})
}

// shutDown takes the node off the network. The control plane of the cluster notices a while later.
func (n *simulatedNode) shutDown() {
	n.mutex.Lock()
	server := n.api
	n.up, n.ready, n.healthy, n.apiServer = false, false, false, ""
	boots := n.boots
	n.mutex.Unlock()

	if server != nil {
		server.Stop()
	}

	n.world.spawn(func() {
		if n.world.pause("node lease", 30*time.Second, 50*time.Second) {
			n.mutex.Lock()
			still := !n.up && n.boots == boots
			n.mutex.Unlock()

			if still {
				n.report(false)
			}
		}
	})
}

// stops claims the reboot of a node. A node that is already on its way down takes another request without effect.
func (n *simulatedNode) stops() bool {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	if n.stopping {
		return false
	}

	n.stopping = true

	return true
}

// restart is a reboot: the node boots what is on its disk.
func (n *simulatedNode) restart() {
	if !n.world.pause("reboot", time.Second, 5*time.Second) {
		return
	}

	n.shutDown()

	if !n.world.pause("boot", 20*time.Second, 120*time.Second) {
		return
	}

	n.mutex.Lock()

	what, installed := actionBooted, n.pending
	if installed != nil {
		unloadable := installed.flavour == flavourRollback || n.world.bootFails(n)

		switch {
		case installed.flavour == flavourPanic, unloadable && !versionBelow(installed.version, firstWithoutFallback):
			// It boots the same version over and over.
			n.lost = true
			n.mutex.Unlock()
			n.world.happened(nodeAction{node: n, what: actionLost, version: installed.version})

			return
		case unloadable:
			what = actionRollback
		default:
			n.talos = installed.version

			if installed.flavour == flavourRenaming {
				n.hostname = "talos-" + n.server
			}
		}
	}

	n.pending, n.pendingRef = nil, ""
	version := n.talos
	n.mutex.Unlock()

	n.boot()
	n.world.happened(nodeAction{node: n, what: what, version: version})
}

// report writes the Node object, as the kubelet does.
func (n *simulatedNode) report(ready bool) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	if n.gone || n.kubernetes == "" {
		return
	}

	n.world.workloads.setNode(nodeReport{
		name: n.hostname, controlPlane: n.controlPlane, ready: ready, talos: n.talos, kubelet: n.kubernetes,
		bootID: n.bootID(), address: storedNet + strconv.Itoa(n.host), providerID: n.providerID,
	})
}

func (n *simulatedNode) renderControlPlane() {
	n.mutex.Lock()
	n.renderings++
	n.apiServer = n.kubernetes
	rendering, resources := n.renderings, n.resources
	n.mutex.Unlock()

	for _, component := range []string{k8s.APIServerID, k8s.ControllerManagerID, k8s.SchedulerID} {
		put(context.Background(), resources, k8s.NewStaticPod(k8s.NamespaceName, component), func(pod *k8s.StaticPod) {
			pod.TypedSpec().Pod = map[string]any{"rendering": strconv.Itoa(rendering)}
		})
		n.reportPod(component, component != k8s.SchedulerID || !n.world.servesOlderMinor(n))
	}

	n.world.spawn(func() { n.awaitScheduler(rendering) })
}

func (n *simulatedNode) reportPod(component string, ready bool) {
	n.mutex.Lock()
	resources, name := n.resources, n.hostname
	n.mutex.Unlock()

	condition := "False"
	if ready {
		condition = "True"
	}

	put(context.Background(), resources, k8s.NewStaticPodStatus(k8s.NamespaceName, "kube-system/"+component+"-"+name),
		func(podStatus *k8s.StaticPodStatus) {
			started := time.Now().UTC().Format(time.RFC3339Nano)

			podStatus.TypedSpec().PodStatus = map[string]any{
				"conditions": []any{map[string]any{typeField: "Ready", statusField: condition}},
				"containerStatuses": []any{map[string]any{
					nameField: component, "state": map[string]any{"running": map[string]any{"startedAt": started}},
				}},
			}
		})
}

// awaitScheduler makes the scheduler ready once every API server it can reach serves what it asks for. KubePrism sends
// it to those of all control plane nodes, and one of an older minor version may lack resources: kube-scheduler 1.37 is
// never ready next to a kube-apiserver 1.36. Here that goes for every minor version. A scheduler that has read everything once stays ready.
func (n *simulatedNode) awaitScheduler(rendering int) {
	for n.world.servesOlderMinor(n) {
		if !n.world.pause("scheduler", time.Second, 15*time.Second) {
			return
		}

		n.mutex.Lock()
		current := n.renderings == rendering && n.apiServer != ""
		n.mutex.Unlock()

		if !current {
			return
		}
	}

	n.reportPod(k8s.SchedulerID, true)
}

// interceptUnary adds latency and faults to a call. A lost answer is one whose effect stays.
func (n *simulatedNode) interceptUnary(
	ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
) (any, error) {
	fault := n.world.nodeFault(n, info.FullMethod)

	if !sleep(ctx, fault.before) {
		return nil, ctx.Err()
	}

	if fault.lost {
		return nil, status.Error(codes.Unavailable, "simulated: connection reset")
	}

	answer, err := handler(ctx, request)

	if fault.answerLost {
		return nil, status.Error(codes.Unavailable, "simulated: connection reset after the request")
	}

	return answer, err
}

func (n *simulatedNode) interceptStream(
	server any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler,
) error {
	fault := n.world.nodeFault(n, info.FullMethod)

	if !sleep(stream.Context(), fault.before) {
		return stream.Context().Err()
	}

	if fault.lost {
		return status.Error(codes.Unavailable, "simulated: connection reset")
	}

	err := handler(server, stream)

	if fault.answerLost {
		return status.Error(codes.Unavailable, "simulated: connection reset after the request")
	}

	return err
}

func (n *simulatedNode) Version(context.Context, *emptypb.Empty) (*machineapi.VersionResponse, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	return &machineapi.VersionResponse{Messages: []*machineapi.Version{{
		Version: &machineapi.VersionInfo{Tag: n.talos},
	}}}, nil
}

func (n *simulatedNode) Read(request *machineapi.ReadRequest, stream grpc.ServerStreamingServer[common.Data]) error {
	if request.GetPath() != "/proc/sys/kernel/random/boot_id" {
		return status.Error(codes.Unknown, syscall.ENOENT.Error())
	}

	n.mutex.Lock()
	bootID := n.bootID()
	n.mutex.Unlock()

	return stream.Send(&common.Data{Bytes: []byte(bootID + "\n")})
}

func (n *simulatedNode) Dmesg(_ *machineapi.DmesgRequest, stream grpc.ServerStreamingServer[common.Data]) error {
	n.mutex.Lock()
	lines := slices.Clone(n.dmesg)
	n.mutex.Unlock()

	for _, line := range lines {
		err := stream.Send(&common.Data{Bytes: []byte("kern: info: [2026-01-01T00:00:00Z]: [talos] " + line)})
		if err != nil {
			return err
		}
	}

	return nil
}

func (n *simulatedNode) Logs(request *machineapi.LogsRequest, stream grpc.ServerStreamingServer[common.Data]) error {
	if request.GetId() != "machined" || request.GetNamespace() != "system" {
		return status.Errorf(codes.Unknown, "log %q was not registered", request.GetId())
	}

	n.mutex.Lock()
	content := []byte(strings.Join(n.serviceLog, "\n") + "\n")
	n.mutex.Unlock()

	// The pieces do not end where the lines do.
	for piece := range slices.Chunk(content, 100) {
		err := stream.Send(&common.Data{Bytes: piece})
		if err != nil {
			return err
		}
	}

	return nil
}

type simulatedImages struct {
	machineapi.UnimplementedImageServiceServer

	node *simulatedNode
}

func (s simulatedImages) Pull(
	request *machineapi.ImageServicePullRequest,
	stream grpc.ServerStreamingServer[machineapi.ImageServicePullResponse],
) error {
	reference := request.GetImageRef()

	found := s.node.world.installerOf(reference)
	if found == nil {
		return status.Errorf(codes.Unknown, "failed to pull image %q: not found", reference)
	}

	// Talos stores repo:tag@digest without the tag.
	repository, digest, pinned := strings.Cut(reference, "@")
	if pinned {
		slash := strings.LastIndex(repository, "/")
		name, _, _ := strings.Cut(repository[slash:], ":")
		reference = repository[:slash] + name + "@" + digest
	}

	if !sleep(stream.Context(), s.node.world.span("pull", time.Second, 40*time.Second)) {
		return stream.Context().Err()
	}

	return stream.Send(&machineapi.ImageServicePullResponse{
		Response: &machineapi.ImageServicePullResponse_Name{Name: reference},
	})
}

type simulatedLifecycle struct {
	machineapi.UnimplementedLifecycleServiceServer

	node *simulatedNode
}

func (s simulatedLifecycle) Upgrade(
	request *machineapi.LifecycleServiceUpgradeRequest,
	stream grpc.ServerStreamingServer[machineapi.LifecycleServiceUpgradeResponse],
) error {
	image := request.GetSource().GetImageName()

	result, err := s.node.install(image, stream.Context(), "kommodity")
	if err != nil {
		return err
	}

	select {
	case code := <-result:
		return stream.Send(&machineapi.LifecycleServiceUpgradeResponse{Progress: &machineapi.LifecycleServiceInstallProgress{
			Response: &machineapi.LifecycleServiceInstallProgress_ExitCode{ExitCode: code},
		}})
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
}

// install runs an installer. It goes on when the client goes away, and then only Talos 1.13 logs that it succeeded.
//
//nolint:revive // The context is the one of the client, which the installer does not depend on.
func (n *simulatedNode) install(image string, client context.Context, by string) (<-chan int32, error) {
	found := n.world.installerOf(image)
	if found == nil {
		return nil, status.Errorf(codes.NotFound, "image %q not found", image)
	}

	n.mutex.Lock()

	if n.installing {
		n.mutex.Unlock()

		return nil, status.Error(codes.FailedPrecondition, "another upgrade is in progress")
	}

	n.installing, n.lastImage = true, image
	boots, running := n.boots, n.talos
	n.log(running, "starting upgrade: installer_image="+image+", source=image",
		`upgrade via LifecycleService started {"component": "machined", "installer_image": "`+image+`"}`,
		`starting upgrade {"component": "machined", "service": "lifecycle", "installer_image": "`+image+`", "source": "image"}`)
	n.mutex.Unlock()

	n.world.happened(nodeAction{node: n, what: actionInstall, version: found.version, by: by})

	result := make(chan int32, 1)
	fails := found.flavour == flavourBroken || n.world.installFails(n)

	n.world.spawn(func() {
		if !n.world.pause("install", 10*time.Second, 120*time.Second) {
			return
		}

		n.mutex.Lock()
		n.installing = false

		if n.boots != boots || !n.up {
			n.mutex.Unlock()

			return
		}

		what, code := actionInstalled, int32(0)
		completed := `upgrade completed {"component": "machined", "service": "lifecycle", "exit_code": 0}`

		switch {
		case fails:
			what, code = actionInstallFails, 1

			n.log(running, "upgrade failed: exit_code=1", "upgrade via LifecycleService failed",
				`upgrade completed {"component": "machined", "service": "lifecycle", "exit_code": 1}`)
		case client.Err() != nil:
			n.pending, n.pendingRef = found, image
			n.log(running, "upgrade completed successfully: exit_code=0", "upgrade via LifecycleService failed", completed)
		default:
			n.pending, n.pendingRef = found, image
			n.log(running, "upgrade completed successfully: exit_code=0", "upgrade via LifecycleService succeeded", completed)
		}

		n.mutex.Unlock()
		n.world.happened(nodeAction{node: n, what: what, version: found.version, by: by})

		result <- code
	})

	return result, nil
}

// log writes about an upgrade where and in the words that the running version does. The caller holds the lock.
func (n *simulatedNode) log(running string, before string, after string, between string) {
	switch {
	case versionBelow(running, firstWithDocuments):
		n.dmesg = append(n.dmesg, before)
	case !versionBelow(running, firstWithNewLog):
		n.dmesg = append(n.dmesg, after)
	default:
		n.serviceLog = append(n.serviceLog, "2026-01-01T00:00:00.000Z INFO "+between)
	}
}

// Upgrade is the machine service upgrade: the node installs and reboots by itself.
func (n *simulatedNode) Upgrade(_ context.Context, request *machineapi.UpgradeRequest) (*machineapi.UpgradeResponse, error) {
	result, err := n.install(request.GetImage(), context.Background(), "kommodity")
	if err != nil {
		return nil, err
	}

	n.world.spawn(func() {
		select {
		case code := <-result:
			if code != 0 {
				return
			}
		case <-n.world.ctx.Done():
			return
		}

		if n.stops() {
			n.world.happened(nodeAction{node: n, what: actionReboot, by: "kommodity"})
			n.restart()
		}
	})

	return &machineapi.UpgradeResponse{Messages: []*machineapi.Upgrade{{Ack: "Upgrade request received"}}}, nil
}

func (n *simulatedNode) Reboot(context.Context, *machineapi.RebootRequest) (*machineapi.RebootResponse, error) {
	if n.stops() {
		n.world.happened(nodeAction{node: n, what: actionReboot, by: "kommodity"})
		n.world.spawn(n.restart)
	}

	return &machineapi.RebootResponse{Messages: []*machineapi.Reboot{{}}}, nil
}

// machineConfiguration is what a node reads from its configuration.
type machineConfiguration struct {
	kubernetes string
	// rebootKey stands for the settings that Talos before 1.14 only takes with a reboot.
	rebootKey string
	documents bool
}

func readConfiguration(data []byte) (machineConfiguration, error) {
	configuration, err := configloader.NewFromBytes(data)
	if err != nil {
		return machineConfiguration{}, fmt.Errorf("the node cannot parse the configuration: %w", err)
	}

	read := machineConfiguration{
		kubernetes: tagOf(configuration.K8sKubeletConfig().Image()),
		documents:  strings.Contains(string(data), "kind: UnattendedInstallConfig"),
	}

	if machine := configuration.Machine(); machine != nil {
		read.rebootKey = machine.Env()[rebootVariable]
	}

	return read, nil
}

func (n *simulatedNode) ApplyConfiguration(
	_ context.Context, request *machineapi.ApplyConfigurationRequest,
) (*machineapi.ApplyConfigurationResponse, error) {
	wanted, err := readConfiguration(request.GetData())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	n.mutex.Lock()
	defer n.mutex.Unlock()

	old := versionBelow(n.talos, firstWithDocuments)
	if old && wanted.documents {
		return nil, status.Error(codes.InvalidArgument, `error decoding document /v1alpha1/UnattendedInstallConfig/: not registered`)
	}

	mode := machineapi.ApplyConfigurationRequest_NO_REBOOT

	if old && wanted.rebootKey != n.rebootKey {
		if request.GetMode() == machineapi.ApplyConfigurationRequest_NO_REBOOT {
			return nil, status.Error(codes.InvalidArgument, "configuration can't be applied in immediate mode\ndiff: changed")
		}

		mode = machineapi.ApplyConfigurationRequest_REBOOT
	}

	answer := &machineapi.ApplyConfigurationResponse{Messages: []*machineapi.ApplyConfiguration{{Mode: mode}}}

	if request.GetDryRun() {
		return answer, nil
	}

	changed := n.configured != wanted.kubernetes
	n.configured, n.rebootKey = wanted.kubernetes, wanted.rebootKey
	boots := n.boots

	switch {
	case mode == machineapi.ApplyConfigurationRequest_REBOOT:
		n.world.spawn(func() {
			if n.stops() {
				n.world.happened(nodeAction{node: n, what: actionReboot, by: "configuration"})
				n.restart()
			}
		})
	case changed && n.ready:
		n.ready = false

		n.world.spawn(func() {
			if n.world.pause("kubelet", 3*time.Second, 40*time.Second) {
				n.startKubelet(boots)
			}
		})
	}

	return answer, nil
}

func (n *simulatedNode) Bootstrap(context.Context, *machineapi.BootstrapRequest) (*machineapi.BootstrapResponse, error) {
	n.world.bootstrap()

	n.mutex.Lock()
	boots := n.boots
	n.mutex.Unlock()

	n.joinEtcd(boots)
	n.world.joinAll()

	return &machineapi.BootstrapResponse{}, nil
}

func (n *simulatedNode) List(
	request *machineapi.ListRequest, stream grpc.ServerStreamingServer[machineapi.FileInfo],
) error {
	n.mutex.Lock()
	hasEtcd := n.etcdData
	n.mutex.Unlock()

	if !hasEtcd && strings.Contains(request.GetRoot(), "etcd") {
		return status.Error(codes.Unknown, "lstat "+request.GetRoot()+": "+syscall.ENOENT.Error())
	}

	return stream.Send(&machineapi.FileInfo{Name: request.GetRoot()})
}

func (n *simulatedNode) ServiceList(context.Context, *emptypb.Empty) (*machineapi.ServiceListResponse, error) {
	quorum := n.world.hasQuorum()

	n.mutex.Lock()
	defer n.mutex.Unlock()

	services := []*machineapi.ServiceInfo{{
		Id: "kubelet", State: "Running", Health: &machineapi.ServiceHealth{Healthy: n.ready},
		Events: &machineapi.ServiceEvents{Events: []*machineapi.ServiceEvent{{State: "Running"}}},
	}}

	if n.controlPlane {
		running := "Running"
		if !n.member {
			running = "Finished"
		}

		services = append(services, &machineapi.ServiceInfo{
			Id: "etcd", State: running, Health: &machineapi.ServiceHealth{Healthy: n.member && n.healthy && quorum},
			Events: &machineapi.ServiceEvents{Events: []*machineapi.ServiceEvent{{State: running}}},
		})
	}

	return &machineapi.ServiceListResponse{Messages: []*machineapi.ServiceList{{Services: services}}}, nil
}

func (n *simulatedNode) EtcdMemberList(
	context.Context, *machineapi.EtcdMemberListRequest,
) (*machineapi.EtcdMemberListResponse, error) {
	n.mutex.Lock()
	learner := n.learner
	n.mutex.Unlock()

	if learner {
		return nil, status.Error(codes.Unavailable, "etcdserver: rpc not supported for learner")
	}

	members := &machineapi.EtcdMembers{}

	for _, member := range n.world.members() {
		members.Members = append(members.Members, &machineapi.EtcdMember{
			Id: uint64(member.host), Hostname: member.name, IsLearner: member.learner, //nolint:gosec // A small number.
		})
	}

	return &machineapi.EtcdMemberListResponse{Messages: []*machineapi.EtcdMembers{members}}, nil
}

func (n *simulatedNode) EtcdForfeitLeadership(
	context.Context, *machineapi.EtcdForfeitLeadershipRequest,
) (*machineapi.EtcdForfeitLeadershipResponse, error) {
	return &machineapi.EtcdForfeitLeadershipResponse{Messages: []*machineapi.EtcdForfeitLeadership{{}}}, nil
}

func (n *simulatedNode) EtcdLeaveCluster(
	context.Context, *machineapi.EtcdLeaveClusterRequest,
) (*machineapi.EtcdLeaveClusterResponse, error) {
	n.leaveEtcd()

	return &machineapi.EtcdLeaveClusterResponse{Messages: []*machineapi.EtcdLeaveCluster{{}}}, nil
}

func (n *simulatedNode) leaveEtcd() {
	n.mutex.Lock()
	was := n.member
	n.member, n.learner, n.healthy = false, false, false
	n.mutex.Unlock()

	if was {
		n.world.happened(nodeAction{node: n, what: actionLeaves})
	}
}

func (n *simulatedNode) EtcdRemoveMemberByID(
	_ context.Context, request *machineapi.EtcdRemoveMemberByIDRequest,
) (*machineapi.EtcdRemoveMemberByIDResponse, error) {
	other := n.world.nodeAt(int(request.GetMemberId())) //nolint:gosec // A small number.

	// As etcd does: the members that stay must have a quorum, so the last one cannot be removed.
	left, healthy := 0, 0

	for _, member := range n.world.members() {
		if other == nil || member.host != other.host {
			left++

			if member.healthy {
				healthy++
			}
		}
	}

	if healthy < left/2+1 {
		return nil, status.Error(codes.Unavailable, "etcdserver: re-configuration failed due to not enough started members")
	}

	if other != nil {
		other.leaveEtcd()
	}

	return &machineapi.EtcdRemoveMemberByIDResponse{Messages: []*machineapi.EtcdRemoveMemberByID{{}}}, nil
}

func (n *simulatedNode) Events(_ *machineapi.EventsRequest, stream grpc.ServerStreamingServer[machineapi.Event]) error {
	// Talos sends an empty event first. No boot event means that the node booted long ago.
	err := stream.Send(&machineapi.Event{})
	if err != nil {
		return err
	}

	<-stream.Context().Done()

	return nil
}
