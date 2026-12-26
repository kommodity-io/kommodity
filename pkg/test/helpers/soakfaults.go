package helpers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8s_wait "k8s.io/apimachinery/pkg/util/wait"
)

const (
	containerReadyTimeout = 3 * time.Minute
	leaseLostAfter        = 15 * time.Second
	nodeLogTimeout        = time.Minute
	talosctlLogs          = "logs"
	hetznerAPIVersion     = "v1beta1"
	postgresSuffix        = "-postgres"
	secondSuffix          = "-second"
)

// KommodityContainers are the containers scripts/hetzner-upgrade-e2e.sh made: <Name>, <Name>-postgres and
// <Name>-second. Docker starts both kommodity containers again when their process fails, as a platform would, but not
// after docker kill or docker stop. The second one is created and not started.
type KommodityContainers struct {
	Name   string
	Server string

	restarts int
	exits    int
	paused   bool
}

// Inject runs a fault of the containers to its end and waits until kommodity answers again.
func (k *KommodityContainers) Inject(ctx context.Context, fault Fault) error {
	switch fault.Kind {
	case FaultKill:
		return k.down(ctx, "kill", fault.For)
	case FaultStop:
		return k.down(ctx, "stop", fault.For)
	case FaultPause:
		k.paused = true

		return errors.Join(
			runDocker(ctx, "pause", k.Name+postgresSuffix),
			sleepContext(ctx, fault.For),
			runDocker(ctx, "unpause", k.Name+postgresSuffix),
			// It still answers for a moment before it notices that the lease is lost.
			sleepContext(ctx, leaseLostAfter),
			waitServerReady(ctx, k.Name, k.Server, containerReadyTimeout),
		)
	case FaultSecond:
		// The first one dies halfway, so that the second one has to take over a running upgrade.
		return errors.Join(
			runDocker(ctx, "start", k.Name+secondSuffix),
			sleepContext(ctx, fault.For/2),   //nolint:mnd // see above
			k.down(ctx, "kill", fault.For/2), //nolint:mnd // see above
			runDocker(ctx, "kill", k.Name+secondSuffix),
		)
	case FaultReset:
	}

	return fmt.Errorf("%w: %s is not a fault of a container", errUnexpectedState, fault.Kind)
}

// Restore ends whatever fault is running, for a test that failed in the middle of one.
func (k *KommodityContainers) Restore(ctx context.Context) {
	_ = runDocker(ctx, "unpause", k.Name+postgresSuffix)
	_ = runDocker(ctx, "kill", k.Name+secondSuffix)
	_ = StartContainer(ctx, k.Name, k.Server, containerReadyTimeout)
}

// CheckExits returns how often kommodity exited by itself since the last call while its database was there. It fails
// when a process crashed.
func (k *KommodityContainers) CheckExits(ctx context.Context, since time.Time) (int, error) {
	err := k.countExits(ctx)
	if err != nil {
		return 0, err
	}

	exits := k.exits
	k.exits = 0
	k.paused = false

	return exits, errors.Join(CheckNoCrash(ctx, k.Name, since), CheckNoCrash(ctx, k.Name+secondSuffix, since))
}

// CheckNoCrash fails when a kommodity process crashed since a moment. Docker starts it again, so a crash does not show
// otherwise.
func CheckNoCrash(ctx context.Context, container string, since time.Time) error {
	//nolint:gosec // the name comes from the test
	output, err := exec.CommandContext(ctx, "docker", "logs", "--since", since.Format(time.RFC3339), container).
		CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to read the log of %s: %w", container, err)
	}

	crash := FindCrash(string(output))
	if crash != "" {
		return fmt.Errorf("%w: %s: %s", errContainerCrashed, container, crash)
	}

	return nil
}

// down ends kommodity with docker kill or docker stop and starts it again after a while.
func (k *KommodityContainers) down(ctx context.Context, command string, duration time.Duration) error {
	err := k.countExits(ctx)
	if err != nil {
		return err
	}

	err = errors.Join(runDocker(ctx, command, k.Name), sleepContext(ctx, duration))
	if err != nil {
		return err
	}

	k.restarts = 0 // docker start sets the count back

	return StartContainer(ctx, k.Name, k.Server, containerReadyTimeout)
}

// countExits adds the restarts since the last call. A process that cannot reach its database exits by design.
func (k *KommodityContainers) countExits(ctx context.Context) error {
	//nolint:gosec // the name comes from the test
	output, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.RestartCount}}", k.Name).Output()
	if err != nil {
		return fmt.Errorf("failed to inspect %s: %w", k.Name, err)
	}

	count, err := strconv.Atoi(strings.TrimSpace(string(output)))
	if err != nil {
		return fmt.Errorf("failed to read the restarts of %s: %w", k.Name, err)
	}

	if !k.paused {
		k.exits += max(0, count-k.restarts)
	}

	k.restarts = count

	return nil
}

// FindCrash returns the line with which the Go runtime reports a crash.
func FindCrash(output string) string {
	for line := range strings.Lines(output) {
		if strings.HasPrefix(line, "panic: ") || strings.HasPrefix(line, "fatal error: ") {
			return strings.TrimSpace(line)
		}
	}

	return ""
}

func sleepContext(ctx context.Context, duration time.Duration) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("stopped waiting: %w", ctx.Err())
	case <-time.After(duration):
		return nil
	}
}

// ResetServer cuts the power of the server of a machine and turns it on again.
func (c *UpgradeCluster) ResetServer(ctx context.Context, machineName string) error {
	machine, err := c.resource(capiGroup, "machines").Get(ctx, machineName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get machine %s: %w", machineName, err)
	}

	providerID, _, _ := unstructured.NestedString(machine.Object, "spec", "providerID")

	serverID, err := parseHetznerProviderID(providerID)
	if err != nil {
		return fmt.Errorf("machine %s: %w", machineName, err)
	}

	return resetHetznerServer(ctx, c.hetzner, c.Name, serverID)
}

// resetHetznerServer resets a server only if it carries the label of the cluster.
func resetHetznerServer(ctx context.Context, client *hcloud.Client, clusterName string, serverID int64) error {
	servers, err := listHetznerClusterServers(ctx, client, clusterName)
	if err != nil {
		return err
	}

	for _, server := range servers {
		if server.ID != serverID {
			continue
		}

		action, _, err := client.Server.Reset(ctx, server)
		if err != nil {
			return fmt.Errorf("failed to reset server %d: %w", serverID, err)
		}

		err = client.Action.WaitFor(ctx, action)
		if err != nil {
			return fmt.Errorf("server %d was not reset: %w", serverID, err)
		}

		return nil
	}

	return fmt.Errorf("%w: server %d does not belong to cluster %s", errUnexpectedState, serverID, clusterName)
}

// WaitBack waits until a node is Ready after another boot than the one that was observed.
func (c *UpgradeCluster) WaitBack(ctx context.Context, before NodeObservation, timeout time.Duration) error {
	err := k8s_wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			sample, err := c.Observe(pollCtx)
			if err != nil {
				return false, nil //nolint:nilerr // the API server may be on that node
			}

			for _, node := range sample.Nodes {
				if node.Machine == before.Machine && node.Ready && node.BootID != before.BootID {
					return true, nil
				}
			}

			return false, nil
		})
	if err != nil {
		return fmt.Errorf("%w: %s after a reset: %w", errNodeUnreachable, before.Machine, err)
	}

	return nil
}

// SaveDiagnostics writes the objects of the cluster and the logs of its nodes to a directory. It goes on after an
// error, because it runs when something is broken. Secrets and machine configs are never read into it.
func (c *UpgradeCluster) SaveDiagnostics(ctx context.Context, directory string, talosctlPath string) error {
	var errs []error

	objects := map[string]any{}

	for _, kind := range []struct{ group, version, name string }{
		{capiGroup, currentAPIVersion, "clusters"},
		{capiGroup, currentAPIVersion, "machines"},
		{capiGroup, currentAPIVersion, "machinesets"},
		{capiGroup, currentAPIVersion, "machinedeployments"},
		{capiGroup, currentAPIVersion, "machinehealthchecks"},
		{"controlplane.cluster.x-k8s.io", currentAPIVersion, "taloscontrolplanes"},
		{"infrastructure.cluster.x-k8s.io", hetznerAPIVersion, "hetznerclusters"},
		{"infrastructure.cluster.x-k8s.io", hetznerAPIVersion, "hcloudmachines"},
	} {
		list, err := c.dynamicClient.Resource(schema.GroupVersionResource{
			Group: kind.group, Version: kind.version, Resource: kind.name,
		}).Namespace(upgradeNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to list %s: %w", kind.name, err))

			continue
		}

		for index := range list.Items {
			redact(list.Items[index].Object)
		}

		objects[kind.name] = list.Items
	}

	sample, err := c.Observe(ctx)
	objects["observation"] = sample

	return errors.Join(append(errs, err, WriteResult(directory, "objects", objects),
		c.saveNodeLogs(ctx, directory, talosctlPath))...)
}

// redact removes what can hold the machine config or a credential, and what only takes space.
func redact(object map[string]any) {
	unstructured.RemoveNestedField(object, "metadata", "managedFields")
	unstructured.RemoveNestedField(object, "spec", "controlPlaneConfig")

	annotations, _, _ := unstructured.NestedMap(object, "metadata", "annotations")
	for name := range annotations {
		if !strings.Contains(name, "in-place") && !strings.Contains(name, "remediation") {
			unstructured.RemoveNestedField(object, "metadata", "annotations", name)
		}
	}
}

func (c *UpgradeCluster) saveNodeLogs(ctx context.Context, directory string, talosctlPath string) error {
	talosconfig, err := c.Talosconfig(ctx)
	if err != nil {
		return err
	}

	// The talosconfig goes to the work directory, which the script deletes.
	talosctl, err := NewTalosctl(talosctlPath, c.WorkDir, c.Name, talosconfig)
	if err != nil {
		return err
	}

	machines, err := c.list(ctx, "machines")
	if err != nil {
		return err
	}

	var errs []error

	for _, machine := range machines {
		node := observeMachine(machine)

		commands := [][]string{{"dmesg"}, {"services"}, {talosctlLogs, "machined"}, {talosctlLogs, "kubelet"}}
		if node.ControlPlane {
			commands = append(commands, []string{talosctlLogs, "etcd"})
		}

		for _, command := range commands {
			logCtx, cancel := context.WithTimeout(ctx, nodeLogTimeout)
			output, err := talosctl.Node(logCtx, node.Address, command...)

			cancel()

			file := filepath.Join(directory, node.Machine+"-"+command[len(command)-1]+".log")
			errs = append(errs, err, os.WriteFile(file, []byte(output), filePermission))
		}
	}

	return errors.Join(errs...)
}
