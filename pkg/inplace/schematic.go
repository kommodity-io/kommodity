package inplace

import (
	"context"
	"fmt"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	//nolint:gosec // G101: a name, not a credential
	talosconfigSecretSuffix = "-talosconfig"
	talosconfigSecretKey    = "talosconfig"

	// modulesExtension is a virtual extension Talos adds when an extension has kernel modules.
	modulesExtension = "modules.dep"

	schematicTimeout = 10 * time.Second
)

type schematicKey struct {
	machine types.UID
	bootID  string
}

// runningSchematic asks a node for its schematic. The answer holds until the next boot.
func (c *Client) runningSchematic(ctx context.Context, node node) (RunningSchematic, error) {
	key := schematicKey{machine: node.machineUID, bootID: node.bootID}

	cached, found := c.schematics.Get(key)
	if found {
		if schematic, valid := cached.(RunningSchematic); valid {
			return schematic, nil
		}
	}

	ctx, cancel := context.WithTimeout(ctx, schematicTimeout)
	defer cancel()

	schematic, err := c.schematic(ctx, node.cluster, node.addresses)
	if err != nil {
		return RunningSchematic{}, wait("the node does not answer which image it runs: %v", err)
	}

	if node.bootID != "" {
		c.schematics.Add(key, schematic)
	}

	return schematic, nil
}

// newSchematicReader reads the schematic over the Talos API with the talosconfig CABPT keeps for each cluster.
func newSchematicReader(client ctrlclient.Client) SchematicReader {
	return func(ctx context.Context, cluster types.NamespacedName, endpoints []string) (RunningSchematic, error) {
		if len(endpoints) == 0 {
			return RunningSchematic{}, errNoAddresses
		}

		secret := &corev1.Secret{}
		key := types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name + talosconfigSecretSuffix}

		err := client.Get(ctx, key, secret)
		if err != nil {
			return RunningSchematic{}, fmt.Errorf("failed to read talosconfig secret %s: %w", key, err)
		}

		config, err := talosconfig.FromBytes(secret.Data[talosconfigSecretKey])
		if err != nil {
			return RunningSchematic{}, fmt.Errorf("failed to parse talosconfig secret %s: %w", key, err)
		}

		talos, err := talosclient.New(ctx,
			talosclient.WithDefaultGRPCDialOptions(),
			talosclient.WithEndpoints(endpoints...),
			talosclient.WithConfig(config))
		if err != nil {
			return RunningSchematic{}, fmt.Errorf("failed to create Talos client: %w", err)
		}

		defer func() { _ = talos.Close() }()

		extensions, err := safe.StateListAll[*runtime.ExtensionStatus](ctx, talos.COSI)
		if err != nil {
			return RunningSchematic{}, fmt.Errorf("failed to list system extensions: %w", err)
		}

		return schematicFrom(extensions), nil
	}
}

// schematicFrom reads the schematic ID from the virtual extension an image factory adds, which every supported Talos
// version reports. The version of that extension is the ID.
func schematicFrom(extensions safe.List[*runtime.ExtensionStatus]) RunningSchematic {
	schematic := RunningSchematic{}

	for extension := range extensions.All() {
		metadata := extension.TypedSpec().Metadata

		switch metadata.Name {
		case constants.ImageFactorySchematicExtensionName:
			schematic.ID = metadata.Version
		case modulesExtension:
		default:
			schematic.Extensions = append(schematic.Extensions, metadata.Name)
		}
	}

	return schematic
}
