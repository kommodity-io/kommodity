package helpers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	k8s_wait "k8s.io/apimachinery/pkg/util/wait"
)

const (
	talosBootIDFile = "/proc/sys/kernel/random/boot_id"
	talosBootPoll   = time.Second
	configFileMode  = 0o600
)

// Talosctl runs the talosctl binary named by TALOSCTL against nodes it can reach directly.
type Talosctl struct {
	Path        string
	Talosconfig string
}

// NewTalosctl writes the client configuration to the work directory and returns a runner.
func NewTalosctl(path string, workDir string, name string, talosconfig []byte) (Talosctl, error) {
	file := filepath.Join(workDir, name+"-talosconfig")

	err := os.WriteFile(file, talosconfig, configFileMode)
	if err != nil {
		return Talosctl{}, fmt.Errorf("failed to write the talosconfig: %w", err)
	}

	return Talosctl{Path: path, Talosconfig: file}, nil
}

// Node runs a command against one node and returns its output.
func (t Talosctl) Node(ctx context.Context, address string, arguments ...string) (string, error) {
	return t.Via(ctx, address, address, arguments...)
}

// Via runs talosctl against one node through the API of another one.
func (t Talosctl) Via(ctx context.Context, endpoint string, node string, arguments ...string) (string, error) {
	arguments = append([]string{"--talosconfig", t.Talosconfig, "-e", endpoint, "-n", node}, arguments...)

	return t.Run(ctx, arguments...)
}

// Run runs a command and returns its output.
func (t Talosctl) Run(ctx context.Context, arguments ...string) (string, error) {
	//nolint:gosec // the binary is the one the test script downloaded
	output, err := exec.CommandContext(ctx, t.Path, arguments...).CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("talosctl %s failed: %w: %s", strings.Join(arguments, " "), err, output)
	}

	return string(output), nil
}

// Boot is what a node runs since its last boot.
type Boot struct {
	BootID   string `json:"bootId"`
	Talos    string `json:"talos"`
	Platform string `json:"platform"`
	// Bootloader is grub or systemd-boot. GRUB puts BOOT_IMAGE on the kernel command line.
	Bootloader string `json:"bootloader"`
}

// ReadBoot asks the Talos API of a node what it runs.
func ReadBoot(ctx context.Context, talosconfig []byte, address string) (Boot, error) {
	var boot Boot

	err := withTalosNode(ctx, talosconfig, address, func(nodeCtx context.Context, client *talosclient.Client) error {
		commandLine, err := readTalosFile(nodeCtx, client, "/proc/cmdline")
		if err != nil {
			return err
		}

		boot.Bootloader = "systemd-boot"
		if strings.Contains(commandLine, "BOOT_IMAGE=") {
			boot.Bootloader = "grub"
		}

		boot.Platform, err = readTalosPlatform(nodeCtx, client)
		if err != nil {
			return err
		}

		boot.BootID, err = readTalosFile(nodeCtx, client, talosBootIDFile)
		if err != nil {
			return err
		}

		boot.Talos, err = readTalosVersion(nodeCtx, client)

		return err
	})

	return boot, err
}

// RebootTimes records how long a node was away.
type RebootTimes struct {
	// Total is from the start of the watch to the first answer after the reboot.
	Total time.Duration `json:"totalNanoseconds"`
	// Down is from the last answer before the reboot to the first one after it.
	Down time.Duration `json:"downNanoseconds"`
}

// WaitRebooted waits until a node answers with another boot ID than before.
func WaitRebooted(
	ctx context.Context,
	talosconfig []byte,
	address string,
	before Boot,
	timeout time.Duration,
) (Boot, RebootTimes, error) {
	var (
		after Boot
		times RebootTimes
	)

	started := time.Now()
	lastAnswer := started

	err := k8s_wait.PollUntilContextTimeout(ctx, talosBootPoll, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			boot, err := ReadBoot(pollCtx, talosconfig, address)
			if err != nil {
				return false, nil //nolint:nilerr // down
			}

			now := time.Now()

			if boot.BootID == before.BootID {
				lastAnswer = now

				return false, nil
			}

			after = boot
			times = RebootTimes{Total: now.Sub(started), Down: now.Sub(lastAnswer)}

			return true, nil
		})
	if err != nil {
		return after, times, fmt.Errorf("%w at %s: %w", errNodeUnreachable, address, err)
	}

	return after, times, nil
}

// ManualNodes creates the servers of the manual check and removes nothing: the caller sweeps by run label.
type ManualNodes struct {
	client *hcloud.Client
	run    HetznerRun
	config HetznerPlanConfig
}

// NewManualNodes returns a server factory for the run.
func NewManualNodes(run HetznerRun, config HetznerPlanConfig) (*ManualNodes, error) {
	client, err := getHetznerClient()
	if err != nil {
		return nil, err
	}

	return &ManualNodes{client: client, run: run, config: config}, nil
}

// Create creates a server from the snapshot with this caph-image-name and returns its address. It gets no user
// data, so Talos starts in maintenance mode and waits for a config.
func (m *ManualNodes) Create(ctx context.Context, name string, imageName string) (string, error) {
	images, err := m.client.Image.AllWithOpts(ctx, hcloud.ImageListOpts{
		LabelSelector: "caph-image-name=" + imageName + "," + HetznerRunLabel + "=" + m.run.ID,
		Type:          []hcloud.ImageType{hcloud.ImageTypeSnapshot},
	})
	if err != nil {
		return "", fmt.Errorf("failed to list snapshots: %w", err)
	}

	if len(images) != 1 {
		return "", fmt.Errorf("%w: %d snapshots are named %s", errUnexpectedState, len(images), imageName)
	}

	result, _, err := m.client.Server.Create(ctx, hcloud.ServerCreateOpts{
		Name:       m.run.ID + "-" + name,
		ServerType: &hcloud.ServerType{Name: m.config.ServerType},
		Image:      images[0],
		Location:   &hcloud.Location{Name: m.config.Location},
		Labels:     map[string]string{HetznerRunLabel: m.run.ID},
	})
	if err != nil {
		return "", fmt.Errorf("failed to create server %s: %w", name, err)
	}

	err = m.client.Action.WaitFor(ctx, append(result.NextActions, result.Action)...)
	if err != nil {
		return "", fmt.Errorf("server %s did not start: %w", name, err)
	}

	return result.Server.PublicNet.IPv4.IP.String(), nil
}

// TalosResource returns the spec of one Talos resource, for records.
func (t Talosctl) TalosResource(ctx context.Context, address string, resource string) any {
	output, err := t.Node(ctx, address, "get", resource, "-o", "json")
	if err != nil {
		return "not available: " + err.Error()
	}

	var value struct {
		Spec any `json:"spec"`
	}

	err = json.Unmarshal([]byte(output), &value)
	if err != nil {
		return output
	}

	return value.Spec
}
