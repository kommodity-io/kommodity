package inplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/siderolabs/cluster-api-bootstrap-provider-talos/pkg/inplace"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	"github.com/siderolabs/cluster-api-control-plane-provider-talos/controllers"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/lru"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimecatalog "sigs.k8s.io/cluster-api/api/runtime/catalog"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	runtimev1 "sigs.k8s.io/cluster-api/api/runtime/v1beta2"
	runtimeclient "sigs.k8s.io/cluster-api/pkg/runtimesdk/client"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// handlerName is the only extension handler this client knows.
const handlerName = "kommodity-talos"

// SchematicReader returns what a node reports about the image it runs.
type SchematicReader func(
	ctx context.Context,
	cluster types.NamespacedName,
	endpoints []string,
) (RunningSchematic, error)

// EtcdReader returns the state of the etcd member of each machine, by machine name.
type EtcdReader func(
	ctx context.Context,
	controlPlane *controlplanev1.TalosControlPlane,
	machines []clusterv1.Machine,
) map[string]controllers.EtcdMemberState

// Options holds what a Client needs. Client, APIReader and Inspector are required.
type Options struct {
	// Client reads from the cache of the manager and writes.
	Client ctrlclient.Client
	// APIReader reads without a cache.
	APIReader ctrlclient.Reader
	// Inspector reads installer images. It should be shared by the whole process.
	Inspector *InstallerInspector
	// SchematicReader asks a node for its schematic. The default uses the Talos API.
	SchematicReader SchematicReader
	// NodeClientFactory and NodeDrainer replace the access of the update handler to a node. The defaults use the
	// Talos API and the workload cluster.
	NodeClientFactory inplace.NodeClientFactory
	NodeDrainer       inplace.NodeDrainer
	// EtcdReader asks control plane machines for the state of their etcd members. The default uses the Talos API.
	EtcdReader EtcdReader
}

// Client is a Cluster API runtime client that serves the in-place update hooks in this process. The CABPT handler
// computes the patches and does the work on the node. This package decides whether an update may start.
//
// One instance must be shared by all reconcilers, because the handler keeps running upgrades in memory.
type Client struct {
	client     ctrlclient.Client
	apiReader  ctrlclient.Reader
	inspector  *InstallerInspector
	handler    *inplace.Handler
	schematic  SchematicReader
	schematics *lru.Cache
	etcd       EtcdReader

	// holds has the reason for every reboot that is held back at the moment, by machine.
	holds sync.Map
}

var _ runtimeclient.Client = &Client{}

// NewClient creates a Client.
func NewClient(options Options) *Client {
	client := &Client{
		client:     options.Client,
		apiReader:  options.APIReader,
		inspector:  options.Inspector,
		schematic:  options.SchematicReader,
		schematics: lru.New(cacheSize),
		etcd:       options.EtcdReader,
	}

	if client.schematic == nil {
		client.schematic = newSchematicReader(options.Client)
	}

	if client.etcd == nil {
		client.etcd = newEtcdReader(options.Client)
	}

	client.handler = inplace.NewHandler(options.Client, inplace.Options{
		NodeClientFactory: options.NodeClientFactory,
		NodeDrainer:       options.NodeDrainer,
		InstallerCheck:    client.checkInstaller,
		BeforeReboot:      client.awaitQuorum,
	})

	return client
}

// WarmUp does nothing: the handler is built in.
func (c *Client) WarmUp(_ *runtimev1.ExtensionConfigList) error {
	return nil
}

// IsReady is always true.
func (c *Client) IsReady() bool {
	return true
}

// Discover is not supported. Kommodity has no external runtime extensions.
func (c *Client) Discover(_ context.Context, _ *runtimev1.ExtensionConfig) (*runtimev1.ExtensionConfig, error) {
	return nil, errExternalExtension
}

// Register is not supported. Kommodity has no external runtime extensions.
func (c *Client) Register(_ *runtimev1.ExtensionConfig) error {
	return errExternalExtension
}

// Unregister is not supported. Kommodity has no external runtime extensions.
func (c *Client) Unregister(_ *runtimev1.ExtensionConfig) error {
	return errExternalExtension
}

// GetAllExtensions returns the built-in handler for the hooks it serves. The hooks that ask whether an object can be
// updated in place are served for owners that opted in only. For all others there is no extension, and Cluster API
// replaces their machines. UpdateMachine is always served, so that an update that has started can finish.
func (c *Client) GetAllExtensions(
	ctx context.Context,
	hook runtimecatalog.Hook,
	forObject ctrlclient.Object,
) ([]string, error) {
	return c.extensions(ctx, hook, forObject)
}

// CallAllExtensions calls the built-in handler if it serves the hook for this object.
func (c *Client) CallAllExtensions(
	ctx context.Context,
	hook runtimecatalog.Hook,
	forObject ctrlclient.Object,
	request runtimehooksv1.RequestObject,
	response runtimehooksv1.ResponseObject,
) error {
	names, err := c.extensions(ctx, hook, forObject)
	if err != nil || len(names) == 0 {
		return err
	}

	return c.call(ctx, request, response)
}

// CallExtension calls the built-in handler.
func (c *Client) CallExtension(
	ctx context.Context,
	_ runtimecatalog.Hook,
	_ ctrlclient.Object,
	_ string,
	request runtimehooksv1.RequestObject,
	response runtimehooksv1.ResponseObject,
	_ ...runtimeclient.CallExtensionOption,
) error {
	return c.call(ctx, request, response)
}

// ForControlPlane returns the client for the Talos control plane provider.
func (c *Client) ForControlPlane() ControlPlaneCaller {
	return ControlPlaneCaller{client: c}
}

func (c *Client) extensions(ctx context.Context, hook runtimecatalog.Hook, object metav1.Object) ([]string, error) {
	switch hook.(type) {
	case func(*runtimehooksv1.UpdateMachineRequest, *runtimehooksv1.UpdateMachineResponse):
		return []string{handlerName}, nil
	case func(*runtimehooksv1.CanUpdateMachineRequest, *runtimehooksv1.CanUpdateMachineResponse),
		func(*runtimehooksv1.CanUpdateMachineSetRequest, *runtimehooksv1.CanUpdateMachineSetResponse):
		owner, err := c.ownerOf(ctx, object)
		if err != nil {
			return nil, err
		}

		if !owner.wantsInPlace() {
			return nil, nil
		}

		return []string{handlerName}, nil
	default:
		return nil, nil
	}
}

// ControlPlaneCaller adapts a Client to the narrower interface the Talos control plane provider asks for.
type ControlPlaneCaller struct {
	client *Client
}

// GetAllExtensions is Client.GetAllExtensions.
func (c ControlPlaneCaller) GetAllExtensions(
	ctx context.Context,
	hook runtimecatalog.Hook,
	forObject metav1.Object,
) ([]string, error) {
	return c.client.extensions(ctx, hook, forObject)
}

// CallExtension is Client.CallExtension.
func (c ControlPlaneCaller) CallExtension(
	ctx context.Context,
	_ runtimecatalog.Hook,
	_ metav1.Object,
	_ string,
	request any,
	response any,
) error {
	return c.client.call(ctx, request, response)
}

// ReplacementBlocked returns why a control plane machine must not be replaced, empty if it may be. The provider asks
// for machines it cannot offer to the CanUpdateMachine hook, and would replace them.
func (c ControlPlaneCaller) ReplacementBlocked(ctx context.Context, machine *clusterv1.Machine) (string, error) {
	owner, err := c.client.ownerOf(ctx, machine)
	if err != nil || !owner.wantsInPlace() {
		return "", err
	}

	return whyNotReplaced(owner, machine), nil
}

func whyNotReplaced(owner owner, machine *clusterv1.Machine) string {
	err := owner.checkStrategy()
	if err != nil {
		return err.Error()
	}

	_, err = ExpectedPlatform(machine.Spec.InfrastructureRef.Kind)
	if err != nil {
		return err.Error()
	}

	_, err = nodeOf(machine)
	if err != nil {
		return err.Error() + ". Delete the Machine to replace it"
	}

	return "its owner is updated in place only"
}

// call serves one hook. The request is copied, because it points into the caches of the callers.
func (c *Client) call(ctx context.Context, request any, response any) error {
	var result interface {
		GetStatus() runtimehooksv1.ResponseStatus
		GetMessage() string
	}

	var err error

	switch out := response.(type) {
	case *runtimehooksv1.CanUpdateMachineResponse:
		result, err = out, serve(ctx, request, out, c.canUpdateMachine)
	case *runtimehooksv1.CanUpdateMachineSetResponse:
		result, err = out, serve(ctx, request, out, c.canUpdateMachineSet)
	case *runtimehooksv1.UpdateMachineResponse:
		result, err = out, serve(ctx, request, out, c.updateMachine)
	default:
		return fmt.Errorf("%w: %T", errUnknownHook, response)
	}

	if err != nil {
		return err
	}

	if result.GetStatus() != runtimehooksv1.ResponseStatusSuccess {
		return fmt.Errorf("%w: %s", errHookFailed, result.GetMessage())
	}

	return nil
}

func serve[Request any, Response any](
	ctx context.Context,
	request any,
	response *Response,
	handle func(context.Context, *Request, *Response) error,
) error {
	raw, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("failed to encode hook request: %w", err)
	}

	copied := new(Request)

	err = json.Unmarshal(raw, copied)
	if err != nil {
		return fmt.Errorf("failed to decode hook request: %w", err)
	}

	return handle(ctx, copied, response)
}

// answer is what the two CanUpdate hooks have in common.
type answer struct {
	common     *runtimehooksv1.CommonRetryResponse
	operations **[]runtimehooksv1.MachineUpdateOperation
}

// give turns the outcome of the checks into a hook response. A nil outcome allows an update in place and nothing else.
// Cluster API keeps a refusal and a permission for 5 minutes, and a wait no longer than the wait asks for. Other
// errors are returned and not kept at all.
func (a answer) give(outcome error) error {
	*a.operations = &[]runtimehooksv1.MachineUpdateOperation{}

	refused, isRefused := errors.AsType[*RefusedError](outcome)
	waiting, isWaiting := errors.AsType[*waitError](outcome)

	switch {
	case outcome == nil:
		*a.operations = &[]runtimehooksv1.MachineUpdateOperation{runtimehooksv1.MachineUpdateOperationUpdateInPlace}
	case isRefused:
		a.common.Message = refused.Message
	case isWaiting:
		a.common.Message = waiting.message
		a.common.RetryAfterSeconds = waitSeconds
	default:
		return outcome
	}

	return nil
}

//nolint:dupl // The two hooks have the same steps on different types.
func (c *Client) canUpdateMachine(
	ctx context.Context,
	request *runtimehooksv1.CanUpdateMachineRequest,
	response *runtimehooksv1.CanUpdateMachineResponse,
) error {
	c.handler.DoCanUpdateMachine(ctx, request, response)

	if response.Status != runtimehooksv1.ResponseStatusSuccess {
		return nil
	}

	change, err := changeOfMachine(request, response)
	if err != nil {
		return err
	}

	if change.replacesOnly() {
		return nil
	}

	machine := &clusterv1.Machine{}

	err = c.client.Get(ctx, ctrlclient.ObjectKeyFromObject(&request.Current.Machine), machine)
	if err != nil {
		return fmt.Errorf("failed to read machine %s: %w", request.Current.Machine.Name, err)
	}

	owner, err := c.ownerOf(ctx, machine)
	if err != nil {
		return err
	}

	return answer{common: &response.CommonRetryResponse, operations: &response.AllowedOperations}.
		give(c.checkControlPlaneMachine(ctx, change, owner, machine))
}

//nolint:dupl // See canUpdateMachine.
func (c *Client) canUpdateMachineSet(
	ctx context.Context,
	request *runtimehooksv1.CanUpdateMachineSetRequest,
	response *runtimehooksv1.CanUpdateMachineSetResponse,
) error {
	c.handler.DoCanUpdateMachineSet(ctx, request, response)

	if response.Status != runtimehooksv1.ResponseStatusSuccess {
		return nil
	}

	change, err := changeOfMachineSet(request, response)
	if err != nil {
		return err
	}

	if change.replacesOnly() {
		return nil
	}

	machineSet := &clusterv1.MachineSet{}

	err = c.client.Get(ctx, ctrlclient.ObjectKeyFromObject(&request.Current.MachineSet), machineSet)
	if err != nil {
		return fmt.Errorf("failed to read machine set %s: %w", request.Current.MachineSet.Name, err)
	}

	owner, err := c.ownerOf(ctx, machineSet)
	if err != nil {
		return err
	}

	return answer{common: &response.CommonRetryResponse, operations: &response.AllowedOperations}.
		give(c.checkPool(ctx, change, owner, machineSet))
}
