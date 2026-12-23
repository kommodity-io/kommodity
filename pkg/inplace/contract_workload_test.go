package inplace_test

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
)

const (
	statusKind = "Status"
	nodeKind   = "Node"

	workloadPort  = 6443
	nodesPath     = "/api/v1/nodes"
	coreVersion   = "v1"
	controlRole   = "node-role.kubernetes.io/control-plane"
	kubernetesTag = "v1.36.1"
)

// workloadCluster is an API server with Nodes and nothing else. All other resources are empty.
type workloadCluster struct {
	mutex   sync.Mutex
	changed *sync.Cond
	version int
	nodes   map[string]*corev1.Node
	log     []nodeChange
	closed  bool
}

type nodeChange struct {
	version int
	kind    string
	node    *corev1.Node
}

type nodeReport struct {
	name         string
	controlPlane bool
	ready        bool
	talos        string
	kubelet      string
	bootID       string
	address      string
	providerID   string
}

func newWorkloadCluster() *workloadCluster {
	cluster := &workloadCluster{nodes: map[string]*corev1.Node{}, version: 1}
	cluster.changed = sync.NewCond(&cluster.mutex)

	return cluster
}

func (c *workloadCluster) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	path := request.URL.Path

	switch {
	case path == "/version":
		reply(writer, http.StatusOK, map[string]string{"major": "1", "minor": "36", "gitVersion": kubernetesTag})
	case path == "/api":
		reply(writer, http.StatusOK, metav1.APIVersions{
			Kind: "APIVersions", Versions: []string{coreVersion},
		})
	case path == "/apis":
		reply(writer, http.StatusOK, workloadGroups())
	case workloadResources[path] != nil:
		reply(writer, http.StatusOK, resourceList(path))
	case path == nodesPath:
		c.serveNodes(writer, request)
	case strings.HasPrefix(path, nodesPath+"/"):
		name, _, _ := strings.Cut(strings.TrimPrefix(path, nodesPath+"/"), "/")
		c.serveNode(writer, request, name)
	case request.Method == http.MethodGet && strings.HasPrefix(path, "/api"):
		serveEmpty(writer, request)
	default:
		reply(writer, http.StatusOK, map[string]string{})
	}
}

func (c *workloadCluster) serve(t *testing.T, address string, authority certificateAuthority) {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp",
		net.JoinHostPort(address, strconv.Itoa(workloadPort)))
	require.NoError(t, err)

	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: c, ReadHeaderTimeout: time.Minute}}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{*authority.serve(t, address)}, MinVersion: tls.VersionTLS12}
	server.StartTLS()

	t.Cleanup(func() {
		c.mutex.Lock()
		c.closed = true
		c.changed.Broadcast()
		c.mutex.Unlock()

		server.CloseClientConnections()
		server.Close()
	})
}

func (c *workloadCluster) store(kind string, node *corev1.Node) {
	c.version++
	node.ResourceVersion = strconv.Itoa(c.version)

	if kind == "DELETED" {
		delete(c.nodes, node.Name)
	} else {
		c.nodes[node.Name] = node
	}

	c.log = append(c.log, nodeChange{version: c.version, kind: kind, node: node.DeepCopy()})
	c.changed.Broadcast()
}

func (c *workloadCluster) setNode(report nodeReport) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	kind := "MODIFIED"
	node := c.nodes[report.name].DeepCopy()

	if node == nil {
		kind = "ADDED"
		node = &corev1.Node{
			Name: report.name, UID: types.UID(report.name), CreationTimestamp: metav1.Now(),
			Labels: map[string]string{"kubernetes.io/hostname": report.name}}

		if report.controlPlane {
			node.Labels[controlRole] = ""
		}
	}

	ready := corev1.ConditionFalse
	if report.ready {
		ready = corev1.ConditionTrue
	}

	if len(node.Status.Conditions) == 0 || node.Status.Conditions[0].Status != ready {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}

		for _, pressure := range []corev1.NodeConditionType{
			corev1.NodeMemoryPressure, corev1.NodeDiskPressure, corev1.NodePIDPressure,
		} {
			node.Status.Conditions = append(node.Status.Conditions,
				corev1.NodeCondition{Type: pressure, Status: corev1.ConditionFalse})
		}

		for index := range node.Status.Conditions {
			node.Status.Conditions[index].Reason = "Kubelet"
			node.Status.Conditions[index].LastTransitionTime = metav1.Now()
		}
	}

	node.Status.NodeInfo = corev1.NodeSystemInfo{
		OSImage: "Talos (" + report.talos + ")", KubeletVersion: report.kubelet, BootID: report.bootID,
		Architecture: amd64, OperatingSystem: linuxOS, MachineID: report.name,
	}
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: report.address}}

	if report.providerID != "" {
		node.Spec.ProviderID = report.providerID
	}

	c.store(kind, node)
}

func (c *workloadCluster) serveNodes(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	if query.Get("watch") == "" {
		c.mutex.Lock()
		defer c.mutex.Unlock()

		list := corev1.NodeList{Kind: "NodeList", APIVersion: coreVersion,
			ResourceVersion: strconv.Itoa(c.version)}

		for _, node := range c.nodes {
			if strings.Contains(query.Get("labelSelector"), controlRole) && !isLeader(node) {
				continue
			}

			list.Items = append(list.Items, *node)
		}

		reply(writer, http.StatusOK, list)

		return
	}

	if !refuseWatchList(writer, request) {
		c.watchNodes(writer, request)
	}
}

func (c *workloadCluster) watchNodes(writer http.ResponseWriter, request *http.Request) {
	from, _ := strconv.Atoi(request.URL.Query().Get("resourceVersion"))
	stop := make(chan struct{})

	defer close(stop)

	go func() {
		select {
		case <-request.Context().Done():
			c.mutex.Lock()
			defer c.mutex.Unlock()

			c.changed.Broadcast()
		case <-stop:
		}
	}()

	startWatch(writer)

	for {
		changes, open := c.after(request, from)
		if !open {
			return
		}

		for _, change := range changes {
			from = change.version
			node := change.node
			node.TypeMeta = metav1.TypeMeta{Kind: nodeKind, APIVersion: coreVersion}
			//nolint:errchkjson // Nobody is left to tell.
			_ = json.NewEncoder(writer).Encode(map[string]any{typeField: change.kind, "object": node})
		}

		_ = http.NewResponseController(writer).Flush()
	}
}

func isLeader(node *corev1.Node) bool {
	_, leader := node.Labels[controlRole]

	return leader
}

// after waits for changes newer than a version.
func (c *workloadCluster) after(request *http.Request, version int) ([]nodeChange, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for {
		if c.closed || request.Context().Err() != nil {
			return nil, false
		}

		var changes []nodeChange

		for _, change := range c.log {
			if change.version > version {
				change.node = change.node.DeepCopy()
				changes = append(changes, change)
			}
		}

		if len(changes) > 0 {
			return changes, true
		}

		c.changed.Wait()
	}
}

func (c *workloadCluster) serveNode(writer http.ResponseWriter, request *http.Request, name string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	node := c.nodes[name].DeepCopy()
	if node == nil {
		notFound(writer, name)

		return
	}

	switch request.Method {
	case http.MethodPatch:
		patched, err := patchNode(node, request)
		if err != nil {
			reply(writer, http.StatusBadRequest, metav1.Status{
				Kind: statusKind, APIVersion: coreVersion,
				Status: metav1.StatusFailure, Message: err.Error(), Code: http.StatusBadRequest,
			})

			return
		}

		node = patched
		c.store("MODIFIED", node)
	case http.MethodDelete:
		c.store("DELETED", node)
	}

	node = node.DeepCopy()
	node.TypeMeta = metav1.TypeMeta{Kind: nodeKind, APIVersion: coreVersion}
	reply(writer, http.StatusOK, node)
}

func patchNode(node *corev1.Node, request *http.Request) (*corev1.Node, error) {
	patch, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read patch: %w", err)
	}

	original, err := json.Marshal(node)
	if err != nil {
		return nil, fmt.Errorf("failed to encode node: %w", err)
	}

	var patched []byte

	//nolint:exhaustive // The other kinds are not used.
	switch contentType := types.PatchType(request.Header.Get("Content-Type")); contentType {
	case types.StrategicMergePatchType:
		patched, err = strategicpatch.StrategicMergePatch(original, patch, corev1.Node{})
	case types.MergePatchType:
		patched, err = jsonpatch.MergePatch(original, patch)
	default:
		return nil, fmt.Errorf("%w: %s", http.ErrNotSupported, contentType)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to apply patch: %w", err)
	}

	result := &corev1.Node{}

	err = json.Unmarshal(patched, result)
	if err != nil {
		return nil, fmt.Errorf("failed to decode node: %w", err)
	}

	return result, nil
}

// workloadResources are the resources other than Nodes that kommodity looks for, by the path of their group version.
//
//nolint:gochecknoglobals // A constant table.
var workloadResources = map[string][]metav1.APIResource{
	"/api/v1": {
		{Name: "nodes", SingularName: "node", Kind: nodeKind},
		{Name: "namespaces", SingularName: "namespace", Kind: "Namespace"},
		{Name: "pods", SingularName: "pod", Kind: "Pod", Namespaced: true},
		{Name: "configmaps", SingularName: "configmap", Kind: "ConfigMap", Namespaced: true},
		{Name: "secrets", SingularName: "secret", Kind: "Secret", Namespaced: true},
		{Name: "persistentvolumes", SingularName: "persistentvolume", Kind: "PersistentVolume"},
		{
			Name: "persistentvolumeclaims", SingularName: "persistentvolumeclaim",
			Kind: "PersistentVolumeClaim", Namespaced: true,
		},
	},
	"/apis/apps/v1": {
		{Name: "daemonsets", SingularName: "daemonset", Kind: "DaemonSet", Namespaced: true},
		{Name: "deployments", SingularName: "deployment", Kind: "Deployment", Namespaced: true},
	},
	"/apis/storage.k8s.io/v1": {{Name: "volumeattachments", SingularName: "volumeattachment", Kind: "VolumeAttachment"}},
}

func workloadGroups() metav1.APIGroupList {
	groups := metav1.APIGroupList{Kind: "APIGroupList", APIVersion: coreVersion}

	for _, group := range []string{"apps", "storage.k8s.io"} {
		version := metav1.GroupVersionForDiscovery{GroupVersion: group + "/v1", Version: coreVersion}
		groups.Groups = append(groups.Groups, metav1.APIGroup{
			Name: group, Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version,
		})
	}

	return groups
}

func resourceList(path string) metav1.APIResourceList {
	list := metav1.APIResourceList{
		Kind: "APIResourceList", APIVersion: coreVersion,
		GroupVersion: strings.TrimPrefix(strings.TrimPrefix(path, "/apis/"), "/api/"),
	}

	for _, resource := range workloadResources[path] {
		resource.Verbs = metav1.Verbs{"get", "list", "watch", "create", "patch", "update", "delete"}
		list.APIResources = append(list.APIResources, resource)
	}

	return list
}

// serveEmpty answers for a resource that has no objects.
func serveEmpty(writer http.ResponseWriter, request *http.Request) {
	path := request.URL.Path

	for prefix, resources := range workloadResources {
		rest, below := strings.CutPrefix(path, prefix+"/")
		if !below {
			continue
		}

		for _, resource := range resources {
			if !strings.HasSuffix(rest, resource.Name) {
				continue
			}

			if request.URL.Query().Get("watch") != "" {
				if !refuseWatchList(writer, request) {
					startWatch(writer)
					<-request.Context().Done()
				}

				return
			}

			reply(writer, http.StatusOK, map[string]any{
				"kind": resource.Kind + "List", "apiVersion": resourceList(prefix).GroupVersion,
				metadataField: map[string]string{"resourceVersion": "1"}, "items": []any{},
			})

			return
		}
	}

	notFound(writer, path)
}

// refuseWatchList makes a client list before it watches, as with an API server that has no streaming lists.
func refuseWatchList(writer http.ResponseWriter, request *http.Request) bool {
	if request.URL.Query().Get("sendInitialEvents") == "" {
		return false
	}

	reply(writer, http.StatusUnprocessableEntity, metav1.Status{
		Kind: statusKind, APIVersion: coreVersion, Status: metav1.StatusFailure,
		Reason: metav1.StatusReasonInvalid, Code: http.StatusUnprocessableEntity,
	})

	return true
}

func startWatch(writer http.ResponseWriter) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(writer).Flush()
}

func notFound(writer http.ResponseWriter, name string) {
	reply(writer, http.StatusNotFound, metav1.Status{
		Kind: statusKind, APIVersion: coreVersion, Status: metav1.StatusFailure,
		Reason: metav1.StatusReasonNotFound, Message: name + " not found", Code: http.StatusNotFound,
	})
}

func reply(writer http.ResponseWriter, code int, content any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(code)
	_ = json.NewEncoder(writer).Encode(content) //nolint:errchkjson // Nobody is left to tell.
}
