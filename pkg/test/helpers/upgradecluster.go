package helpers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8s_wait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// UpgradeStateAnnotation is where kommodity records the phase of a Talos upgrade on the Machine.
	UpgradeStateAnnotation = "bootstrap.cluster.x-k8s.io/in-place-upgrade"

	updateInProgressAnnotation = "in-place-updates.internal.cluster.x-k8s.io/update-in-progress"
	skipRemediationAnnotation  = "cluster.x-k8s.io/skip-remediation"
	updateFailedReason         = "InPlaceUpdateFailed"
	controlPlaneLabel          = "cluster.x-k8s.io/control-plane"
	clusterNameLabel           = "cluster.x-k8s.io/cluster-name"
	capiGroup                  = "cluster.x-k8s.io"
	currentAPIVersion          = "v1beta2"
	upgradeNamespace           = "default"
	hetznerProviderIDPrefix    = "hcloud://"

	watchInterval  = 2 * time.Second
	probeInterval  = time.Second
	requestTimeout = 5 * time.Second
	talosTimeout   = 20 * time.Second
	settledSamples = 5
	resultsMode    = 0o755
	replicasField  = "replicas"
)

var (
	talosOSImage     = regexp.MustCompile(`\((v[^)]+)\)`)
	platformArgument = regexp.MustCompile(`(?:^|\s)talos\.platform=(\S+)`)
)

// ClusterValues are the chart values a row of the upgrade matrix changes.
type ClusterValues struct {
	Name          string
	Talos         string
	Kubernetes    string
	ImageName     string
	Installer     string // empty means the strategy Replace
	ControlPlanes int
	Workers       int
	ServerType    string
	Location      string
}

// chartValues returns the overrides on top of values.hetzner.yaml.
func (v ClusterValues) chartValues() map[string]any {
	strategy := "Replace"
	if v.Installer != "" {
		strategy = "InPlace"
	}

	return map[string]any{
		"kommodity": map[string]any{
			"upgradeStrategy": strategy,
			"provider":        map[string]any{"hetzner": map[string]any{"region": v.Location}},
			"controlplane":    map[string]any{replicasField: v.ControlPlanes, "sku": v.ServerType},
			"nodepools": map[string]any{
				"default": map[string]any{replicasField: v.Workers, "sku": v.ServerType},
			},
		},
		"talos": map[string]any{
			"version":        v.Talos,
			"imageName":      v.ImageName,
			"installerImage": v.Installer,
			// The extension is not in factory images. The Talos control plane provider bootstraps instead.
			"autoBootstrap": map[string]any{"enabled": false},
		},
		"kubernetes": map[string]any{"version": v.Kubernetes},
	}
}

// UpgradeCluster drives one test cluster through a running kommodity.
type UpgradeCluster struct {
	Name      string
	Kommodity *rest.Config
	WorkDir   string

	dynamicClient dynamic.Interface
	client        kubernetes.Interface
	hetzner       *hcloud.Client
}

// NewUpgradeCluster returns a handle on the cluster, which need not exist yet.
func NewUpgradeCluster(name string, kommodity *rest.Config, workDir string) (*UpgradeCluster, error) {
	dynamicClient, err := dynamic.NewForConfig(kommodity)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}

	client, err := kubernetes.NewForConfig(kommodity)
	if err != nil {
		return nil, fmt.Errorf("failed to create client: %w", err)
	}

	hetzner, err := getHetznerClient()
	if err != nil {
		return nil, err
	}

	return &UpgradeCluster{
		Name:          name,
		Kommodity:     kommodity,
		WorkDir:       workDir,
		dynamicClient: dynamicClient,
		client:        client,
		hetzner:       hetzner,
	}, nil
}

// Apply renders the chart and applies it with kubectl, as values.hetzner.yaml prescribes. Helm's own upgrade
// conflicts on controlPlaneEndpoint.host and deletes the old machine templates.
func (c *UpgradeCluster) Apply(ctx context.Context, values ClusterValues) error {
	manifest, err := RenderClusterChart(ctx, values, c.WorkDir)
	if err != nil {
		return err
	}

	// Not on a command line, and without the user's kubeconfig.
	//nolint:gosec // the server is the kommodity under test
	command := exec.CommandContext(ctx, "kubectl", "--kubeconfig", os.DevNull, "--cache-dir", os.DevNull,
		"--server", c.Kommodity.Host, "--namespace", upgradeNamespace, "apply", "-f", "-")
	command.Stdin = bytes.NewReader(manifest)

	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("kubectl apply failed: %w: %s", err, output)
	}

	for line := range strings.Lines(string(output)) {
		if !strings.HasSuffix(strings.TrimSpace(line), "unchanged") {
			log.Printf("  %s", strings.TrimSpace(line))
		}
	}

	return nil
}

// RenderClusterChart runs helm template with the values and returns the manifest.
func RenderClusterChart(ctx context.Context, values ClusterValues, workDir string) ([]byte, error) {
	repoRoot, err := FindRepoRoot()
	if err != nil {
		return nil, err
	}

	encoded, err := json.Marshal(values.chartValues())
	if err != nil {
		return nil, fmt.Errorf("failed to encode chart values: %w", err)
	}

	valuesFile := filepath.Join(workDir, values.Name+"-values.json")

	err = os.WriteFile(valuesFile, encoded, filePermission)
	if err != nil {
		return nil, fmt.Errorf("failed to write chart values: %w", err)
	}

	chart := filepath.Join(repoRoot, "charts", "kommodity-cluster")

	var stderr bytes.Buffer

	//nolint:gosec // the arguments come from the test
	command := exec.CommandContext(ctx, "helm", "template", values.Name, chart, "--namespace", upgradeNamespace,
		"-f", filepath.Join(chart, hetznerValuesFile), "-f", valuesFile)
	command.Stderr = &stderr

	manifest, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("helm template failed: %w: %s", err, stderr.String())
	}

	return manifest, nil
}

// CreateHetznerSecret stores the API token of the environment where the chart expects it.
func CreateHetznerSecret(ctx context.Context, client kubernetes.Interface, namespace string) error {
	_, err := client.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		Name: "hetzner",
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"hcloud": []byte(os.Getenv("HCLOUD_TOKEN"))},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create the hetzner secret: %w", err)
	}

	return nil
}

// Exists reports whether kommodity has the cluster.
func (c *UpgradeCluster) Exists(ctx context.Context) (bool, error) {
	_, err := c.resource(capiGroup, "clusters").Get(ctx, c.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("failed to get cluster %s: %w", c.Name, err)
	}

	return true, nil
}

// Delete deletes the cluster and waits until kommodity has removed it and its servers.
func (c *UpgradeCluster) Delete(ctx context.Context, timeout time.Duration) error {
	err := c.resource(capiGroup, "clusters").Delete(ctx, c.Name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete cluster %s: %w", c.Name, err)
	}

	err = k8s_wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			exists, existsErr := c.Exists(pollCtx)

			return existsErr == nil && !exists, nil
		})
	if err != nil {
		return fmt.Errorf("cluster %s was not deleted: %w", c.Name, err)
	}

	return WaitForHetznerServersDeletion(ctx, c.Name, timeout)
}

// Observe reads all machines and their nodes. A machine without a node has only its name.
func (c *UpgradeCluster) Observe(ctx context.Context) (Sample, error) {
	// Machines first: a node may then look newer than its machine, never older.
	machines, err := c.list(ctx, "machines")
	if err != nil {
		return Sample{}, err
	}

	workload, err := c.workload(ctx)
	if err != nil {
		return Sample{}, err
	}

	nodes, err := workload.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return Sample{}, fmt.Errorf("failed to list the nodes of %s: %w", c.Name, err)
	}

	byName := map[string]corev1.Node{}
	for _, node := range nodes.Items {
		byName[node.Name] = node
	}

	sample := Sample{Time: time.Now()}

	for _, machine := range machines {
		nodeName, _, _ := unstructured.NestedString(machine.Object, "status", "nodeRef", "name")
		node, found := byName[nodeName]

		observation := observeMachine(machine)
		if found {
			observeNode(&observation, node)
		}

		sample.Nodes = append(sample.Nodes, observation)
	}

	slices.SortFunc(sample.Nodes, func(a NodeObservation, b NodeObservation) int {
		return strings.Compare(a.Machine, b.Machine)
	})

	return sample, nil
}

func observeMachine(machine unstructured.Unstructured) NodeObservation {
	_, controlPlane := machine.GetLabels()[controlPlaneLabel]
	_, updating := machine.GetAnnotations()[updateInProgressAnnotation]
	_, skipRemediation := machine.GetAnnotations()[skipRemediationAnnotation]

	var state struct {
		Phase string `json:"phase"`
	}

	annotation, found := machine.GetAnnotations()[UpgradeStateAnnotation]
	if found {
		err := json.Unmarshal([]byte(annotation), &state)
		if err != nil || state.Phase == "" {
			state.Phase = "unreadable"
		}
	}

	return NodeObservation{
		Machine: machine.GetName(), ControlPlane: controlPlane, Address: machineAddress(machine),
		Phase: state.Phase, Updating: updating, SkipRemediation: skipRemediation, Failed: updateFailure(machine),
	}
}

// updateFailure returns the message of a failed in-place update.
func updateFailure(machine unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(machine.Object, "status", "conditions")

	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition["reason"] == updateFailedReason {
			message, _ := condition["message"].(string)

			return message
		}
	}

	return ""
}

// machineAddress returns the public IPv4 address CAPH reports.
func machineAddress(machine unstructured.Unstructured) string {
	addresses, _, _ := unstructured.NestedSlice(machine.Object, "status", "addresses")

	for _, item := range addresses {
		entry, _ := item.(map[string]any)
		address, _ := entry["address"].(string)

		if entry["type"] == string(corev1.NodeExternalIP) && !strings.Contains(address, ":") {
			return address
		}
	}

	return ""
}

func observeNode(observation *NodeObservation, node corev1.Node) {
	observation.Node = node.Name
	observation.BootID = node.Status.NodeInfo.BootID
	observation.Kubernetes = node.Status.NodeInfo.KubeletVersion
	observation.Cordoned = node.Spec.Unschedulable

	match := talosOSImage.FindStringSubmatch(node.Status.NodeInfo.OSImage)
	if match != nil {
		observation.Talos = match[1]
	}

	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			observation.Ready = condition.Status == corev1.ConditionTrue
		}
	}
}

// States adds to an observation what only the Talos API and the Hetzner API know.
func (c *UpgradeCluster) States(ctx context.Context) ([]NodeState, error) {
	sample, err := c.Observe(ctx)
	if err != nil {
		return nil, err
	}

	machines, err := c.list(ctx, "machines")
	if err != nil {
		return nil, err
	}

	servers, err := listHetznerClusterServers(ctx, c.hetzner, c.Name)
	if err != nil {
		return nil, err
	}

	images := serverImages(servers)

	byName := map[string]unstructured.Unstructured{}
	for _, machine := range machines {
		byName[machine.GetName()] = machine
	}

	states := make([]NodeState, 0, len(sample.Nodes))

	for _, observation := range sample.Nodes {
		machine := byName[observation.Machine]
		state := NodeState{NodeObservation: observation, MachineUID: string(machine.GetUID())}

		providerID, _, _ := unstructured.NestedString(machine.Object, "spec", "providerID")

		state.ServerID, err = parseHetznerProviderID(providerID)
		if err != nil {
			return nil, fmt.Errorf("machine %s: %w", observation.Machine, err)
		}

		imageID, found := images[state.ServerID]
		if !found {
			return nil, fmt.Errorf("%w: machine %s names server %d, which does not exist",
				errMachinesChanged, observation.Machine, state.ServerID)
		}

		state.ImageID = imageID

		err = c.readTalos(ctx, &state)
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", observation.Node, err)
		}

		states = append(states, state)
	}

	return states, nil
}

// serverImages maps each server to the image it was created from.
func serverImages(servers []*hcloud.Server) map[int64]int64 {
	images := map[int64]int64{}

	for _, server := range servers {
		images[server.ID] = 0
		if server.Image != nil {
			images[server.ID] = server.Image.ID
		}
	}

	return images
}

func parseHetznerProviderID(providerID string) (int64, error) {
	number, found := strings.CutPrefix(providerID, hetznerProviderIDPrefix)
	if !found {
		return 0, fmt.Errorf("%w: %q", errBadProviderID, providerID)
	}

	serverID, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %q: %w", errBadProviderID, providerID, err)
	}

	return serverID, nil
}

// Talosconfig returns the client configuration kommodity generated for the cluster.
func (c *UpgradeCluster) Talosconfig(ctx context.Context) ([]byte, error) {
	secret, err := c.client.CoreV1().Secrets(upgradeNamespace).Get(ctx, c.Name+"-talosconfig", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get the talosconfig of %s: %w", c.Name, err)
	}

	return secret.Data["talosconfig"], nil
}

// withTalosNode calls use with a client connected to one node.
func withTalosNode(
	ctx context.Context,
	talosconfig []byte,
	address string,
	use func(ctx context.Context, client *talosclient.Client) error,
) error {
	if address == "" {
		return errNodeAddress
	}

	config, err := clientconfig.FromBytes(talosconfig)
	if err != nil {
		return fmt.Errorf("failed to parse the talosconfig: %w", err)
	}

	client, err := talosclient.New(ctx, talosclient.WithConfig(config), talosclient.WithEndpoints(address))
	if err != nil {
		return fmt.Errorf("failed to create a Talos client: %w", err)
	}

	defer func() { _ = client.Close() }()

	nodeCtx, cancel := context.WithTimeout(talosclient.WithNode(ctx, address), talosTimeout)
	defer cancel()

	return use(nodeCtx, client)
}

func readTalosFile(ctx context.Context, client *talosclient.Client, path string) (string, error) {
	reader, err := client.Read(ctx, path)
	if err != nil {
		return "", fmt.Errorf("failed to open %s: %w", path, err)
	}

	defer func() { _ = reader.Close() }()

	content, err := io.ReadAll(reader)
	if err != nil {
		return "", fmt.Errorf("failed to read %s: %w", path, err)
	}

	return strings.TrimSpace(string(content)), nil
}

func readTalosPlatform(ctx context.Context, client *talosclient.Client) (string, error) {
	commandLine, err := readTalosFile(ctx, client, "/proc/cmdline")
	if err != nil {
		return "", err
	}

	match := platformArgument.FindStringSubmatch(commandLine)
	if match == nil {
		return "", nil
	}

	return match[1], nil
}

func readTalosVersion(ctx context.Context, client *talosclient.Client) (string, error) {
	response, err := client.Version(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to read the Talos version: %w", err)
	}

	for _, message := range response.GetMessages() {
		return message.GetVersion().GetTag(), nil
	}

	return "", errNoOSVersion
}

// Settled returns nil when the cluster is at the target and no update runs or is waiting.
func (c *UpgradeCluster) Settled(ctx context.Context, values ClusterValues) error {
	sample, err := c.Observe(ctx)
	if err != nil {
		return err
	}

	target := UpgradeTarget{Talos: values.Talos, Kubernetes: values.Kubernetes}

	for _, node := range sample.Nodes {
		if !target.reached(node) || !node.idle() {
			return fmt.Errorf("%w: %+v", errNotSettled, node)
		}
	}

	if len(sample.Nodes) != values.ControlPlanes+values.Workers {
		return fmt.Errorf("%w: there are %d machines", errNotSettled, len(sample.Nodes))
	}

	owners, err := c.owners(ctx)
	if err != nil {
		return err
	}

	for _, owner := range owners {
		err = ownerSettled(owner)
		if err != nil {
			return err
		}
	}

	return nil
}

// ownerSettled checks a control plane or MachineDeployment.
func ownerSettled(owner unstructured.Unstructured) error {
	wanted, _, _ := unstructured.NestedInt64(owner.Object, "spec", replicasField)
	observed, _, _ := unstructured.NestedInt64(owner.Object, "status", "observedGeneration")

	if observed != owner.GetGeneration() {
		return fmt.Errorf("%w: %s has unobserved changes", errNotSettled, owner.GetName())
	}

	for _, field := range []string{replicasField, "upToDateReplicas", "readyReplicas"} {
		count, _, _ := unstructured.NestedInt64(owner.Object, "status", field)
		if count != wanted {
			return fmt.Errorf("%w: %s has %d %s of %d", errNotSettled, owner.GetName(), count, field, wanted)
		}
	}

	return componentsHealthy(owner)
}

// componentsHealthy checks the API servers, controller managers and schedulers of a control plane. A MachineDeployment
// has no such condition.
func componentsHealthy(owner unstructured.Unstructured) error {
	if owner.GetKind() != "TalosControlPlane" {
		return nil
	}

	conditions, _, _ := unstructured.NestedSlice(owner.Object, "status", "conditions")

	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition["type"] == "ControlPlaneComponentsHealthy" && condition["status"] == "True" {
			return nil
		}
	}

	return fmt.Errorf("%w: the control plane components of %s are not healthy", errNotSettled, owner.GetName())
}

// WaitSettled waits until the cluster has been settled for a few samples in a row.
func (c *UpgradeCluster) WaitSettled(ctx context.Context, values ClusterValues, timeout time.Duration) error {
	settled := 0
	last := ""

	var lastErr error

	err := k8s_wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			lastErr = c.Settled(pollCtx, values)
			if lastErr == nil {
				settled++

				return settled >= settledSamples, nil
			}

			settled = 0

			if lastErr.Error() != last {
				last = lastErr.Error()
				log.Printf("  waiting: %s", last)
			}

			return false, nil
		})
	if err != nil {
		return fmt.Errorf("cluster %s did not settle: %w: %w", c.Name, err, lastErr)
	}

	return nil
}

// WaitForReason waits until a condition message on the control plane, a MachineDeployment or a Machine contains one
// of the texts, and returns that message.
func (c *UpgradeCluster) WaitForReason(ctx context.Context, timeout time.Duration, texts ...string) (string, error) {
	reason := ""

	err := k8s_wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			objects, err := c.owners(pollCtx)
			if err != nil {
				return false, nil //nolint:nilerr // kommodity may be restarting
			}

			machines, err := c.list(pollCtx, "machines")
			if err != nil {
				return false, nil //nolint:nilerr // kommodity may be restarting
			}

			for _, object := range append(objects, machines...) {
				reason = findReason(object, texts)
				if reason != "" {
					return true, nil
				}
			}

			return false, nil
		})
	if err != nil {
		return "", fmt.Errorf("%w %q: %w", errNoReason, texts, err)
	}

	return reason, nil
}

func findReason(object unstructured.Unstructured, texts []string) string {
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")

	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		message, _ := condition["message"].(string)

		if slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(message, text) }) {
			return fmt.Sprintf("%s %s, condition %v: %s", object.GetKind(), object.GetName(), condition["type"], message)
		}
	}

	return ""
}

// WaitForMachine waits until a machine satisfies the condition and returns it.
func (c *UpgradeCluster) WaitForMachine(
	ctx context.Context,
	timeout time.Duration,
	condition func(node NodeObservation) bool,
) (NodeObservation, error) {
	var found NodeObservation

	// The interval is short because some phases last only seconds.
	err := k8s_wait.PollUntilContextTimeout(ctx, watchInterval/4, timeout, true, //nolint:mnd // see above
		func(pollCtx context.Context) (bool, error) {
			machines, err := c.list(pollCtx, "machines")
			if err != nil {
				return false, nil //nolint:nilerr // kommodity may be restarting
			}

			for _, machine := range machines {
				observation := observeMachine(machine)
				if condition(observation) {
					found = observation

					return true, nil
				}
			}

			return false, nil
		})
	if err != nil {
		return found, fmt.Errorf("%w: %w", errNoMachine, err)
	}

	return found, nil
}

// ForgetUpgrade removes the record of an upgrade attempt, which makes kommodity try the same image again.
func (c *UpgradeCluster) ForgetUpgrade(ctx context.Context, machine string) error {
	patch := []byte(`{"metadata":{"annotations":{"` + UpgradeStateAnnotation + `":null}}}`)

	_, err := c.resource(capiGroup, "machines").
		Patch(ctx, machine, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("failed to remove the upgrade record of %s: %w", machine, err)
	}

	return nil
}

// Watcher samples a cluster and probes its API server in the background.
type Watcher struct {
	cancel       context.CancelFunc
	wait         sync.WaitGroup
	samples      []Sample
	availability Availability
}

// Watch takes a first sample and keeps sampling. Call Stop to get the result.
func (c *UpgradeCluster) Watch(ctx context.Context) (*Watcher, error) {
	first, err := c.Observe(ctx)
	if err != nil {
		return nil, err
	}

	watchCtx, cancel := context.WithCancel(ctx)
	watcher := &Watcher{cancel: cancel, samples: []Sample{first}}

	watcher.wait.Go(func() {
		k8s_wait.UntilWithContext(watchCtx, func(tickCtx context.Context) {
			sample, err := c.Observe(tickCtx)
			if err != nil {
				return // The API server of a single control plane node is down during its reboot.
			}

			if sample.changedFrom(watcher.samples[len(watcher.samples)-1]) {
				watcher.samples = append(watcher.samples, sample)
			}
		}, watchInterval)
	})

	watcher.wait.Go(func() {
		workload, err := c.workload(watchCtx)
		if err != nil {
			watcher.availability.record(time.Now(), err)

			return
		}

		k8s_wait.UntilWithContext(watchCtx, func(tickCtx context.Context) {
			err := workload.Discovery().RESTClient().Get().AbsPath("/readyz").Do(tickCtx).Error()
			if !errors.Is(err, context.Canceled) {
				watcher.availability.record(time.Now(), err)
			}
		}, probeInterval)
	})

	return watcher, nil
}

// resource returns a client for the current version of a CAPI or Talos kind.
func (c *UpgradeCluster) resource(group string, name string) dynamic.ResourceInterface {
	return c.dynamicClient.Resource(schema.GroupVersionResource{
		Group: group, Version: currentAPIVersion, Resource: name,
	}).Namespace(upgradeNamespace)
}

func (c *UpgradeCluster) list(ctx context.Context, name string) ([]unstructured.Unstructured, error) {
	list, err := c.resource(capiGroup, name).List(ctx, metav1.ListOptions{LabelSelector: clusterNameLabel + "=" + c.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to list %s: %w", name, err)
	}

	return list.Items, nil
}

// owners returns the TalosControlPlane and the MachineDeployments.
func (c *UpgradeCluster) owners(ctx context.Context) ([]unstructured.Unstructured, error) {
	controlPlane, err := c.resource("controlplane.cluster.x-k8s.io", "taloscontrolplanes").
		Get(ctx, c.Name+"-controlplane", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get the control plane: %w", err)
	}

	deployments, err := c.list(ctx, "machinedeployments")
	if err != nil {
		return nil, err
	}

	return append([]unstructured.Unstructured{*controlPlane}, deployments...), nil
}

// workload returns a client for the test cluster itself.
func (c *UpgradeCluster) workload(ctx context.Context) (kubernetes.Interface, error) {
	secret, err := c.client.CoreV1().Secrets(upgradeNamespace).Get(ctx, c.Name+"-kubeconfig", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get the kubeconfig of %s: %w", c.Name, err)
	}

	config, err := clientcmd.RESTConfigFromKubeConfig(secret.Data["value"])
	if err != nil {
		return nil, fmt.Errorf("failed to parse the kubeconfig of %s: %w", c.Name, err)
	}

	config.Timeout = requestTimeout

	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create a client for %s: %w", c.Name, err)
	}

	return client, nil
}

func (c *UpgradeCluster) readTalos(ctx context.Context, state *NodeState) error {
	talosconfig, err := c.Talosconfig(ctx)
	if err != nil {
		return err
	}

	return withTalosNode(ctx, talosconfig, state.Address, func(nodeCtx context.Context, client *talosclient.Client) error {
		state.Platform, err = readTalosPlatform(nodeCtx, client)
		if err != nil || !state.ControlPlane {
			return err
		}

		response, err := client.EtcdMemberList(nodeCtx, &machineapi.EtcdMemberListRequest{QueryLocal: true})
		if err != nil {
			return fmt.Errorf("failed to list etcd members: %w", err)
		}

		for _, message := range response.GetMessages() {
			for _, member := range message.GetMembers() {
				if member.GetHostname() == state.Node {
					state.EtcdMember = member.GetId()
				}
			}
		}

		if state.EtcdMember == 0 {
			return fmt.Errorf("%w: %s is not an etcd member", errUnexpectedState, state.Node)
		}

		return nil
	})
}

// Stop ends sampling and returns what was seen.
func (w *Watcher) Stop() ([]Sample, Availability) {
	w.cancel()
	w.wait.Wait()

	return w.samples, w.availability
}

// RowResult is the record of one row of the matrix.
type RowResult struct {
	Row          string         `json:"row"`
	Cluster      string         `json:"cluster"`
	Target       UpgradeTarget  `json:"target"`
	Started      time.Time      `json:"started"`
	Finished     time.Time      `json:"finished"`
	Before       []NodeState    `json:"before"`
	After        []NodeState    `json:"after"`
	Samples      []Sample       `json:"samples"`
	Availability Availability   `json:"availability"`
	Notes        []string       `json:"notes,omitempty"`
	Extra        map[string]any `json:"extra,omitempty"`
}

// WriteResult writes a result as JSON. Results hold no credentials.
func WriteResult(directory string, name string, result any) error {
	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode the result: %w", err)
	}

	err = os.MkdirAll(directory, resultsMode)
	if err != nil {
		return fmt.Errorf("failed to create %s: %w", directory, err)
	}

	err = os.WriteFile(filepath.Join(directory, name+".json"), encoded, filePermission)
	if err != nil {
		return fmt.Errorf("failed to write the result: %w", err)
	}

	return nil
}

// ReadResult reads what WriteResult wrote.
func ReadResult(path string, result any) error {
	encoded, err := os.ReadFile(path) //nolint:gosec // the path is in the work directory of the test
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", path, err)
	}

	err = json.Unmarshal(encoded, result)
	if err != nil {
		return fmt.Errorf("failed to decode %s: %w", path, err)
	}

	return nil
}

// HetznerSnapshotID returns the ID of the snapshot CAPH finds under this name.
func HetznerSnapshotID(ctx context.Context, imageName string) (int64, error) {
	client, err := getHetznerClient()
	if err != nil {
		return 0, err
	}

	images, err := client.Image.AllWithOpts(ctx, hcloud.ImageListOpts{
		LabelSelector: "caph-image-name=" + imageName,
		Type:          []hcloud.ImageType{hcloud.ImageTypeSnapshot},
	})
	if err != nil {
		return 0, fmt.Errorf("failed to list snapshots: %w", err)
	}

	if len(images) != 1 {
		return 0, fmt.Errorf("%w: %d snapshots are named %s", errUnexpectedState, len(images), imageName)
	}

	return images[0].ID, nil
}

// KillContainer kills a container without giving the process a chance to finish.
func KillContainer(ctx context.Context, name string) error {
	return runDocker(ctx, "kill", name)
}

// StartContainer starts a killed container and waits until kommodity answers at the server URL.
func StartContainer(ctx context.Context, name string, server string, timeout time.Duration) error {
	err := runDocker(ctx, "start", name)
	if err != nil {
		return err
	}

	return waitServerReady(ctx, name, server, timeout)
}

func waitServerReady(ctx context.Context, name string, server string, timeout time.Duration) error {
	client := &http.Client{Timeout: requestTimeout}

	err := k8s_wait.PollUntilContextTimeout(ctx, time.Second, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			request, err := http.NewRequestWithContext(pollCtx, http.MethodGet, server+"/readyz", nil)
			if err != nil {
				return false, fmt.Errorf("failed to create a request: %w", err)
			}

			response, err := client.Do(request)
			if err != nil {
				return false, nil //nolint:nilerr // not up yet
			}

			_ = response.Body.Close()

			return response.StatusCode == http.StatusOK, nil
		})
	if err != nil {
		return fmt.Errorf("container %s did not become ready: %w", name, err)
	}

	return nil
}

func runDocker(ctx context.Context, arguments ...string) error {
	//nolint:gosec // the arguments come from the test
	output, err := exec.CommandContext(ctx, "docker", arguments...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker %s failed: %w: %s", arguments[0], err, output)
	}

	return nil
}
