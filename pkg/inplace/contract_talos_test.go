//nolint:wrapcheck,contextcheck // The handlers answer with gRPC errors as they are, and reboots outlive their request.
package inplace_test

import (
	"cmp"
	"context"
	"crypto"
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	cosiv1alpha1 "github.com/cosi-project/runtime/api/v1alpha1"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	cosiserver "github.com/cosi-project/runtime/pkg/state/protobuf/server"
	"github.com/google/uuid"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/resources/k8s"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	talosPort = "50000"

	// How long the parts of an update take on a fake node.
	installTime = 1500 * time.Millisecond
	rebootTime  = 3 * time.Second
	kubeletTime = 2 * time.Second

	// rollbackRepository holds an installer that is fine on paper and does not boot.
	rollbackRepository = "rollback-installer"
	// renamingRepository holds an installer after which the node has lost its hostname.
	renamingRepository = "renaming-installer"

	eventInstall   = "install"
	eventReboot    = "reboot"
	eventBooted    = "booted"
	eventRollback  = "rolled back"
	eventConfigure = "configure"
	eventKubelet   = "kubelet"

	secretKeyCrt = "tls.crt"
	secretKeyKey = "tls.key"
)

// nodeEvent is something a fake node did because of an update.
type nodeEvent struct {
	at           time.Time
	node         string
	controlPlane bool
	what         string
}

// journal is the order of what happened on all nodes of a cluster.
type journal struct {
	mutex  sync.Mutex
	events []nodeEvent
	// listen is called for each event, before the node goes on.
	listen func(event nodeEvent)
}

func (j *journal) add(node *talosNode, what string) {
	event := nodeEvent{at: time.Now(), node: node.name, controlPlane: node.controlPlane, what: what}

	j.mutex.Lock()
	j.events = append(j.events, event)
	listen := j.listen
	j.mutex.Unlock()

	if listen != nil {
		listen(event)
	}
}

func (j *journal) all() []nodeEvent {
	j.mutex.Lock()
	defer j.mutex.Unlock()

	return append([]nodeEvent(nil), j.events...)
}

// talosNode is a server with the part of the Talos API that kommodity uses. It installs, reboots and restarts its
// kubelet the way Talos does, only faster.
type talosNode struct {
	machineapi.UnimplementedMachineServiceServer

	name         string
	address      string
	controlPlane bool
	workload     *workloadCluster
	journal      *journal
	resources    state.State
	members      func() []string

	mutex       sync.Mutex
	hostname    string
	down        bool
	bootID      string
	talos       string
	schematic   string
	installed   string
	dmesg       []string
	kubernetes  string
	renderings  int
	bootstraped bool
	left        bool
}

type imageService struct {
	machineapi.UnimplementedImageServiceServer
}

type lifecycleService struct {
	machineapi.UnimplementedLifecycleServiceServer

	node *talosNode
}

// startTalosNode serves the API of a node and registers it in the workload cluster.
func startTalosNode(t *testing.T, node *talosNode, authority certificateAuthority) {
	t.Helper()

	node.bootID = uuid.NewString()
	node.resources = state.WrapCore(namespaced.NewState(inmem.Build))

	extension := talosruntime.NewExtensionStatus(talosruntime.NamespaceName, "0")
	extension.TypedSpec().Metadata.Name = "schematic"
	extension.TypedSpec().Metadata.Version = node.schematic
	require.NoError(t, node.resources.Create(t.Context(), extension))

	if node.controlPlane {
		node.renderControlPlane()
	}

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(node.address, talosPort))
	require.NoError(t, err)

	server := grpc.NewServer(
		grpc.Creds(credentials.NewServerTLSFromCert(authority.serve(t, node.address))),
		grpc.UnaryInterceptor(func(
			ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
		) (any, error) {
			err := node.reachable()
			if err != nil {
				return nil, err
			}

			return handler(ctx, request)
		}),
		grpc.StreamInterceptor(func(
			server any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler,
		) error {
			err := node.reachable()
			if err != nil {
				return err
			}

			return handler(server, stream)
		}),
	)
	machineapi.RegisterMachineServiceServer(server, node)
	machineapi.RegisterImageServiceServer(server, imageService{})
	machineapi.RegisterLifecycleServiceServer(server, lifecycleService{node: node})
	cosiv1alpha1.RegisterStateServer(server, cosiserver.NewState(node.resources))

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(server.Stop)

	node.report(true)
}

func put[T resource.Resource](ctx context.Context, resources state.State, empty T, change func(T)) {
	err := safe.StateModify(ctx, resources, empty, func(existing T) error {
		change(existing)

		return nil
	})
	if err != nil {
		panic(err)
	}
}

func (n *talosNode) Version(context.Context, *emptypb.Empty) (*machineapi.VersionResponse, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	return &machineapi.VersionResponse{Messages: []*machineapi.Version{{
		Version: &machineapi.VersionInfo{Tag: n.talos},
	}}}, nil
}

func (n *talosNode) Read(request *machineapi.ReadRequest, stream grpc.ServerStreamingServer[common.Data]) error {
	if request.GetPath() != "/proc/sys/kernel/random/boot_id" {
		return status.Error(codes.Unknown, syscall.ENOENT.Error())
	}

	n.mutex.Lock()
	bootID := n.bootID
	n.mutex.Unlock()

	return stream.Send(&common.Data{Bytes: []byte(bootID + "\n")})
}

func (n *talosNode) Dmesg(_ *machineapi.DmesgRequest, stream grpc.ServerStreamingServer[common.Data]) error {
	n.mutex.Lock()
	lines := append([]string(nil), n.dmesg...)
	n.mutex.Unlock()

	for _, line := range lines {
		err := stream.Send(&common.Data{Bytes: []byte("kern: info: [2026-01-01T00:00:00Z]: [talos] " + line)})
		if err != nil {
			return err
		}
	}

	return nil
}

func (imageService) Pull(
	request *machineapi.ImageServicePullRequest,
	stream grpc.ServerStreamingServer[machineapi.ImageServicePullResponse],
) error {
	// Talos stores repo:tag@digest without the tag.
	repository, digest, _ := strings.Cut(request.GetImageRef(), "@")
	repository = repository[:strings.LastIndex(repository, ":")]

	return stream.Send(&machineapi.ImageServicePullResponse{
		Response: &machineapi.ImageServicePullResponse_Name{Name: repository + "@" + digest},
	})
}

func (s lifecycleService) Upgrade(
	request *machineapi.LifecycleServiceUpgradeRequest,
	stream grpc.ServerStreamingServer[machineapi.LifecycleServiceUpgradeResponse],
) error {
	node, image := s.node, request.GetSource().GetImageName()

	node.log(`upgrade via LifecycleService started {"installer_image": "` + image + `"}`)
	node.journal.add(node, eventInstall)
	time.Sleep(installTime)

	node.mutex.Lock()
	node.installed = image
	node.mutex.Unlock()

	node.log("upgrade via LifecycleService succeeded")

	return stream.Send(&machineapi.LifecycleServiceUpgradeResponse{Progress: &machineapi.LifecycleServiceInstallProgress{
		Response: &machineapi.LifecycleServiceInstallProgress_ExitCode{ExitCode: 0},
	}})
}

func (n *talosNode) Reboot(context.Context, *machineapi.RebootRequest) (*machineapi.RebootResponse, error) {
	n.journal.add(n, eventReboot)

	go func() {
		n.mutex.Lock()
		n.down = true
		n.mutex.Unlock()

		n.report(false)
		time.Sleep(rebootTime)

		event := eventBooted

		n.mutex.Lock()
		if strings.Contains(n.installed, "/"+rollbackRepository+"/") {
			event = eventRollback
		} else if n.installed != "" {
			n.talos = testTalos

			if strings.Contains(n.installed, "/"+renamingRepository+"/") {
				n.hostname = "talos-" + n.name
			}
		}

		n.installed = ""
		n.dmesg = nil
		n.bootID = uuid.NewString()
		n.down = false
		n.mutex.Unlock()

		if n.controlPlane {
			n.renderControlPlane()
		}

		time.Sleep(kubeletTime)
		n.report(true)
		n.journal.add(n, event)
	}()

	return &machineapi.RebootResponse{Messages: []*machineapi.Reboot{{}}}, nil
}

// wantedOf reads the Talos and kubelet versions from a rendered machine configuration.
func wantedOf(data []byte) (string, string, error) {
	provider, err := configloader.NewFromBytes(data)
	if err != nil {
		return "", "", fmt.Errorf("the node cannot parse the configuration: %w", err)
	}

	installer := provider.UnattendedInstallConfig().InstallerImage()
	image := provider.K8sKubeletConfig().Image()

	return tagOf(installer), tagOf(image), nil
}

func tagOf(image string) string {
	image, _, _ = strings.Cut(image, "@")

	return image[strings.LastIndex(image, ":")+1:]
}

func (n *talosNode) ApplyConfiguration(
	_ context.Context,
	request *machineapi.ApplyConfigurationRequest,
) (*machineapi.ApplyConfigurationResponse, error) {
	talos, kubernetes, err := wantedOf(request.GetData())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	n.mutex.Lock()
	defer n.mutex.Unlock()

	if !strings.HasPrefix(talos, n.talos) {
		return nil, status.Errorf(codes.InvalidArgument, "configuration for Talos %s sent to %s", talos, n.talos)
	}

	if !request.GetDryRun() && kubernetes != n.kubernetes {
		n.kubernetes = kubernetes

		go n.restartKubernetes()
	}

	return &machineapi.ApplyConfigurationResponse{Messages: []*machineapi.ApplyConfiguration{{
		Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT,
	}}}, nil
}

func (n *talosNode) Bootstrap(context.Context, *machineapi.BootstrapRequest) (*machineapi.BootstrapResponse, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	n.bootstraped = true

	return &machineapi.BootstrapResponse{}, nil
}

func (n *talosNode) List(
	request *machineapi.ListRequest,
	stream grpc.ServerStreamingServer[machineapi.FileInfo],
) error {
	n.mutex.Lock()
	hasEtcd := n.bootstraped
	n.mutex.Unlock()

	if !hasEtcd && strings.Contains(request.GetRoot(), "etcd") {
		return status.Error(codes.Unknown, "lstat "+request.GetRoot()+": "+syscall.ENOENT.Error())
	}

	return stream.Send(&machineapi.FileInfo{Name: request.GetRoot()})
}

func (n *talosNode) ServiceList(context.Context, *emptypb.Empty) (*machineapi.ServiceListResponse, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	service := &machineapi.ServiceInfo{
		Id: "etcd", State: "Running", Health: &machineapi.ServiceHealth{Healthy: true},
		Events: &machineapi.ServiceEvents{Events: []*machineapi.ServiceEvent{{State: "Running"}}},
	}

	if n.left {
		service.State = "Finished"
		service.Events.Events[0].State = "Finished"
	}

	return &machineapi.ServiceListResponse{Messages: []*machineapi.ServiceList{{
		Services: []*machineapi.ServiceInfo{service},
	}}}, nil
}

func (n *talosNode) EtcdMemberList(
	context.Context,
	*machineapi.EtcdMemberListRequest,
) (*machineapi.EtcdMemberListResponse, error) {
	members := &machineapi.EtcdMembers{}

	for index, name := range n.members() {
		members.Members = append(members.Members, &machineapi.EtcdMember{Id: uint64(index) + 1, Hostname: name})
	}

	return &machineapi.EtcdMemberListResponse{Messages: []*machineapi.EtcdMembers{members}}, nil
}

func (n *talosNode) EtcdForfeitLeadership(
	context.Context,
	*machineapi.EtcdForfeitLeadershipRequest,
) (*machineapi.EtcdForfeitLeadershipResponse, error) {
	return &machineapi.EtcdForfeitLeadershipResponse{Messages: []*machineapi.EtcdForfeitLeadership{{}}}, nil
}

func (n *talosNode) EtcdLeaveCluster(
	context.Context,
	*machineapi.EtcdLeaveClusterRequest,
) (*machineapi.EtcdLeaveClusterResponse, error) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	n.left = true

	return &machineapi.EtcdLeaveClusterResponse{Messages: []*machineapi.EtcdLeaveCluster{{}}}, nil
}

func (n *talosNode) Events(_ *machineapi.EventsRequest, stream grpc.ServerStreamingServer[machineapi.Event]) error {
	// Talos sends an empty event first. No boot event means that the node booted long ago.
	err := stream.Send(&machineapi.Event{})
	if err != nil {
		return err
	}

	<-stream.Context().Done()

	return nil
}

func (n *talosNode) reachable() error {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	if n.down {
		return status.Error(codes.Unavailable, "the node is rebooting")
	}

	return nil
}

// report writes the Node object, as the kubelet does.
func (n *talosNode) report(ready bool) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	n.workload.setNode(nodeReport{
		name: cmp.Or(n.hostname, n.name), controlPlane: n.controlPlane, ready: ready,
		talos: n.talos, kubelet: n.kubernetes, bootID: n.bootID, address: n.address,
	})
}

// renderControlPlane writes the static pods and, a moment later in Talos, their status.
func (n *talosNode) renderControlPlane() {
	ctx := context.Background()
	started := time.Now().UTC().Format(time.RFC3339Nano)

	n.mutex.Lock()
	n.renderings++
	rendering := n.renderings
	n.mutex.Unlock()

	for _, component := range []string{k8s.APIServerID, k8s.ControllerManagerID, k8s.SchedulerID} {
		pod := k8s.NewStaticPod(k8s.NamespaceName, component)
		podStatus := k8s.NewStaticPodStatus(k8s.NamespaceName, "kube-system/"+component+"-"+n.name)

		put(ctx, n.resources, pod, func(pod *k8s.StaticPod) {
			pod.TypedSpec().Pod = map[string]any{"rendering": strconv.Itoa(rendering)}
		})
		put(ctx, n.resources, podStatus, func(podStatus *k8s.StaticPodStatus) {
			podStatus.TypedSpec().PodStatus = map[string]any{
				"conditions": []any{map[string]any{"type": "Ready", statusField: "True"}},
				"containerStatuses": []any{map[string]any{
					nameField: component,
					"state":   map[string]any{"running": map[string]any{"startedAt": started}},
				}},
			}
		})
	}
}

func (n *talosNode) log(line string) {
	n.mutex.Lock()
	defer n.mutex.Unlock()

	n.dmesg = append(n.dmesg, line)
}

// upgradeByHand brings a node to a release behind the back of kommodity, as with talosctl.
func (n *talosNode) upgradeByHand(wanted release) {
	n.mutex.Lock()
	n.talos, n.kubernetes, n.bootID = wanted.talos, wanted.kubernetes, uuid.NewString()
	n.mutex.Unlock()

	n.report(true)
}

func (n *talosNode) restartKubernetes() {
	n.journal.add(n, eventConfigure)

	if n.controlPlane {
		n.renderControlPlane()
	}

	time.Sleep(kubeletTime)
	n.report(true)
	n.journal.add(n, eventKubelet)
}

// certificateAuthority signs the serving certificates of the fakes with a CA that kommodity generated.
type certificateAuthority struct {
	certificate *x509.Certificate
	key         crypto.Signer
}

func parseAuthority(t *testing.T, certificate []byte, key []byte) certificateAuthority {
	t.Helper()

	block, _ := pem.Decode(certificate)
	require.NotNil(t, block)

	parsed, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)

	block, _ = pem.Decode(key)
	require.NotNil(t, block)

	var signer any

	for _, parse := range []func([]byte) (any, error){
		x509.ParsePKCS8PrivateKey,
		func(der []byte) (any, error) { return x509.ParseECPrivateKey(der) },
		func(der []byte) (any, error) { return x509.ParsePKCS1PrivateKey(der) },
	} {
		signer, err = parse(block.Bytes)
		if err == nil {
			break
		}
	}

	require.NoError(t, err)
	require.Implements(t, (*crypto.Signer)(nil), signer)

	return certificateAuthority{certificate: parsed, key: signer.(crypto.Signer)} //nolint:forcetypeassert // Above.
}

func (a certificateAuthority) serve(t *testing.T, address string) *tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: address},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP(address)},
	}

	signed, err := x509.CreateCertificate(rand.Reader, template, a.certificate, key.Public(), a.key)
	require.NoError(t, err)

	return &tls.Certificate{Certificate: [][]byte{signed}, PrivateKey: key}
}
