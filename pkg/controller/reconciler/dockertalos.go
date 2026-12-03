package reconciler

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/kommodity-io/kommodity/pkg/logging"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/v1beta1"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	infrav1 "sigs.k8s.io/cluster-api/test/infrastructure/docker/api/v1beta1"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	capilabels "sigs.k8s.io/cluster-api/util/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

const (
	// DockerTalosConfigAppliedCondition is the DockerMachine condition set by
	// the docker-talos reconciler once the Talos machine configuration has
	// been applied over the maintenance API.
	DockerTalosConfigAppliedCondition = "TalosConfigApplied"

	// DockerTalosAppliedConfigSHAAnnotation records the SHA-256 of the last
	// applied Talos machine configuration, gating re-applies.
	DockerTalosAppliedConfigSHAAnnotation = "kommodity.io/talos-applied-config-sha"

	// dockerTalosMaintenancePort is the Talos maintenance API port.
	dockerTalosMaintenancePort = 50000

	// dockerTalosRequeueAfter is the fixed requeue used while waiting for
	// bootstrap data, the machine container, or the maintenance API.
	dockerTalosRequeueAfter = 10 * time.Second

	// dockerTalosApplyTimeout bounds a single ApplyConfiguration attempt.
	dockerTalosApplyTimeout = 2 * time.Minute

	// dockerTalosProbeTimeout bounds a maintenance API probe attempt.
	dockerTalosProbeTimeout = 10 * time.Second

	// dockerTalosConfigSecretSuffix and dockerTalosConfigSecretKey name
	// the cluster's talosconfig secret (written by CABPT) used for the
	// post-apply recovery probe.
	dockerTalosConfigSecretSuffix = "-talosconfig" //nolint:gosec // G101: name suffix, not a credential
	dockerTalosConfigSecretKey    = "talosconfig"

	// dockerTalosReasonConfigApplied is the condition reason once the
	// machine configuration is applied.
	dockerTalosReasonConfigApplied = "ConfigApplied"

	// dockerTalosReasonApplyFailed is the condition reason when applying
	// the machine configuration failed.
	dockerTalosReasonApplyFailed = "ApplyFailed"

	// dockerTalosReasonWaitingForContainer is the condition reason while
	// the machine container has not been created yet.
	dockerTalosReasonWaitingForContainer = "WaitingForContainer"

	// dockerTalosReasonWaitingForMaintenanceAPI is the condition reason while
	// the node's maintenance API is not answering yet.
	dockerTalosReasonWaitingForMaintenanceAPI = "WaitingForMaintenanceAPI"

	// dockerProviderIDPrefix matches CAPD's providerID format
	// (docker:////<containerName>).
	dockerProviderIDPrefix = "docker:////"

	// dockerReadyCondition and dockerBootstrapExecCondition are the
	// upstream CAPD condition types completed by markAdopted.
	dockerReadyCondition         = "Ready"
	dockerBootstrapExecCondition = "BootstrapExecSucceeded"

	// dockerMachineKind is the infrastructure reference kind this
	// reconciler handles.
	dockerMachineKind = "DockerMachine"
)

// TalosMaintenanceClient is the docker-talos apply seam: it reaches a
// maintenance-mode Talos node. Production implementation talks gRPC with
// insecure TLS (no PKI exists before the first apply); tests inject fakes.
type TalosMaintenanceClient interface {
	// Probe reports whether the node's maintenance API is answering.
	Probe(ctx context.Context, containerName string, address string) error
	// ProbeAuthenticated reports whether the node's apid answers with the
	// cluster's talosconfig credentials. A node that has already left
	// maintenance mode (config applied) answers here but not on Probe.
	ProbeAuthenticated(ctx context.Context, containerName string,
		address string, talosConfig []byte) error
	// Apply applies the Talos machine configuration to the node.
	Apply(ctx context.Context, containerName string, address string, config []byte) error
}

// ContainerIPFinder resolves a machine container's IP on the docker network.
type ContainerIPFinder interface {
	ContainerIP(ctx context.Context, containerName string) (string, error)
}

// DockerTalosReconciler applies CABPT bootstrap data to Talos containers
// over the maintenance API and unblocks upstream CAPD, which otherwise tries
// (and fails) to execute the Talos config as kubeadm cloud-init.
type DockerTalosReconciler struct {
	client.Client

	// ClusterCache provides workload cluster clients for the Node
	// providerID patch. Required in production; nil in unit tests.
	ClusterCache clustercache.ClusterCache
	// Talos is the maintenance-API seam. Required.
	Talos TalosMaintenanceClient
	// IPs resolves container IPs. Required.
	IPs ContainerIPFinder
}

// Reconcile applies the bootstrap machine configuration to the Talos
// container owned by a DockerMachine, then flags the DockerMachine as
// bootstrapped so upstream CAPD skips cloud-init exec and publishes
// status.addresses (which unblocks TCCP's etcd bootstrap).
func (r *DockerTalosReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logging.FromContext(ctx)
	logger.Debug("docker-talos reconcile triggered", zap.String("machine", req.Name))

	dockerMachine := &infrav1.DockerMachine{}

	err := r.Get(ctx, req.NamespacedName, dockerMachine)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Deleted meanwhile; nothing to adopt.
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("failed to get DockerMachine %s: %w", req.NamespacedName, err)
	}

	// Deletion and paused clusters are CAPD's business; nothing to apply.
	if !dockerMachine.DeletionTimestamp.IsZero() || annotations.HasPaused(dockerMachine) {
		return ctrl.Result{}, nil
	}

	machine, requeue, err := r.ownerMachine(ctx, dockerMachine)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Requeue: the referenced Machine has not landed yet.
	if requeue {
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}
	// Owner Machine not recorded yet: it settles on its own, nothing to do.
	if machine == nil {
		return ctrl.Result{}, nil
	}

	// Paused cluster: no config applies or bootstrap/providerID changes.
	// Requeue (not plain skip) so an unpause takes effect without a watch
	// event, mirroring the Azure LB probe fixer.
	paused, err := r.clusterPaused(ctx, dockerMachine, machine)
	if err != nil {
		return ctrl.Result{}, err
	}

	if paused {
		logger.Info("Cluster paused; skipping docker-talos adoption",
			zap.String("machine", dockerMachine.Name))

		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	return r.reconcileAdoption(ctx, dockerMachine, machine)
}

// SetupWithManager registers the docker-talos reconciler. It enqueues on
// DockerMachine changes and on owned Machines whose bootstrap secret name
// appears (the trigger for a first apply).
func (r *DockerTalosReconciler) SetupWithManager(
	_ context.Context,
	mgr ctrl.Manager,
	opt ctrlcontroller.Options,
) error {
	if r.Client == nil || r.Talos == nil || r.IPs == nil {
		return fmt.Errorf("docker-talos reconciler: %w", ErrDockerTalosMissingDependency)
	}

	err := ctrl.NewControllerManagedBy(mgr).
		Named("dockertalos").
		For(&infrav1.DockerMachine{}).
		WithOptions(opt).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(r.machineToDockerMachines),
		).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to setup docker-talos reconciler: %w", err)
	}

	return nil
}

// clusterPaused reports whether the owning CAPI Cluster is paused
// (spec.paused) or the DockerMachine carries the cluster.x-k8s.io/paused
// annotation. Machines without a resolvable cluster are never paused.
func (r *DockerTalosReconciler) clusterPaused(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	machine *clusterv1.Machine,
) (bool, error) {
	clusterName, ok := machine.Labels[clusterv1.ClusterNameLabel]
	if !ok {
		return false, nil
	}

	cluster := &clusterv1.Cluster{}

	err := r.Get(ctx, client.ObjectKey{
		Namespace: machine.Namespace,
		Name:      clusterName,
	}, cluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}

		return false, fmt.Errorf("failed to get Cluster %s/%s: %w", machine.Namespace, clusterName, err)
	}

	return annotations.IsPaused(cluster, dockerMachine), nil
}

// machineToDockerMachines enqueues DockerMachines owned by a Machine.
func (r *DockerTalosReconciler) machineToDockerMachines(_ context.Context, o client.Object) []ctrl.Request {
	machine, ok := o.(*clusterv1.Machine)
	if !ok {
		return nil
	}

	if machine.Spec.InfrastructureRef.Kind != dockerMachineKind || machine.Spec.InfrastructureRef.Name == "" {
		return nil
	}

	return []ctrl.Request{{
		Namespace: machine.Spec.InfrastructureRef.Namespace,
		Name:      machine.Spec.InfrastructureRef.Name,
	}}
}

// ownerMachine resolves the CAPI Machine owning the DockerMachine. Returns
// a nil machine when no owner reference is recorded yet; requeue is true
// when the referenced Machine has not landed.
func (r *DockerTalosReconciler) ownerMachine(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
) (*clusterv1.Machine, bool, error) {
	machine, err := capiutil.GetOwnerMachine(ctx, r.Client, dockerMachine.ObjectMeta)
	if err != nil {
		// A dangling owner reference settles when the Machine object lands.
		if apierrors.IsNotFound(err) {
			return nil, true, nil
		}

		return nil, false, fmt.Errorf("failed to get owner Machine: %w", err)
	}

	return machine, false, nil
}

// reconcileAdoption drives one adoption attempt: fetch bootstrap data, gate
// on the applied hash, probe the maintenance API, apply, then unblock CAPD.
func (r *DockerTalosReconciler) reconcileAdoption(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	machine *clusterv1.Machine,
) (ctrl.Result, error) {
	if machine.Spec.Bootstrap.DataSecretName == nil {
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	config, err := r.bootstrapData(ctx, machine)
	if err != nil {
		// CABPT has not produced the secret yet: requeue, don't surface.
		//nolint:nilerr // waiting on CABPT is an expected requeue, not an error
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	hash := configSHA(config)

	// Adopted with the same config: unblock CAPD if it has not noticed
	// yet, otherwise only the Node providerID patch may be pending.
	if dockerMachine.Annotations[DockerTalosAppliedConfigSHAAnnotation] == hash {
		return r.ensureBootstrapped(ctx, dockerMachine, machine)
	}

	// Resolve the container before touching the node. CAPD names machine
	// containers after the owner Machine (MachinePool machines after the
	// DockerMachine itself).
	containerName := machine.Name
	if capilabels.IsMachinePoolOwned(dockerMachine) {
		containerName = dockerMachine.Name
	}

	containerIP, err := r.IPs.ContainerIP(ctx, containerName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to resolve container IP: %w", err)
	}

	if containerIP == "" {
		// CAPD has not created the machine container yet.
		return r.markWaiting(ctx, dockerMachine, dockerTalosReasonWaitingForContainer, "machine container not created yet")
	}

	address := maintenanceAddress(containerIP)

	return r.applyAndRecord(ctx, dockerMachine, machine, containerName, address, config, hash)
}

// applyAndRecord probes the maintenance API, applies the machine config, and
// records the applied hash before any bootstrapped flip.
func (r *DockerTalosReconciler) applyAndRecord(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	machine *clusterv1.Machine,
	containerName string,
	address string,
	config []byte,
	hash string,
) (ctrl.Result, error) {
	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	if dockerMachine.Spec.Bootstrapped {
		// Already adopted (config applied earlier, API now mTLS-only) or
		// a stale cache hides the hash annotation; never downgrade.
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	err := r.Talos.Probe(ctx, containerName, address)
	if err == nil {
		return r.applyConfig(ctx, dockerMachine, machine, containerName, address, config, hash)
	}

	// The insecure probe failed: either the node is still booting, or the
	// config was already applied and the node left maintenance mode. The
	// second case covers a crash between Apply and the annotation patch:
	// without recovery, the machine would wait forever. The cluster's
	// talosconfig (mTLS) distinguishes the two.
	recovered, recoverErr := r.recoverAdoptedNode(ctx, dockerMachine, machine, containerName, address, hash)
	if recoverErr != nil {
		return ctrl.Result{}, recoverErr
	}

	if recovered {
		return r.ensureBootstrapped(ctx, dockerMachine, machine)
	}

	// Still booting: wait for the maintenance API.
	return r.markWaiting(ctx, dockerMachine, dockerTalosReasonWaitingForMaintenanceAPI, err.Error())
}

// applyConfig applies the machine config and records the hash before any
// bootstrapped flip.
func (r *DockerTalosReconciler) applyConfig(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	machine *clusterv1.Machine,
	containerName string,
	address string,
	config []byte,
	hash string,
) (ctrl.Result, error) {
	logger := logging.FromContext(ctx)

	err := r.Talos.Apply(ctx, containerName, address, config)
	if err != nil {
		return r.markApplyFailed(ctx, dockerMachine, err)
	}

	logger.Info("applied Talos machine configuration",
		zap.String("machine", dockerMachine.Name),
		zap.String("namespace", dockerMachine.Namespace),
		zap.String("cluster", dockerMachine.Labels[clusterv1.ClusterNameLabel]),
		zap.String("address", address),
		zap.String("configSHA", hash),
	)

	// Record the hash before flipping bootstrapped: a crash between the
	// two leaves the hash annotation, and the next reconcile re-probes and
	// re-applies (idempotent on the node side).
	err = r.recordAppliedHash(ctx, dockerMachine, hash)
	if err != nil {
		return ctrl.Result{}, err
	}

	return r.ensureBootstrapped(ctx, dockerMachine, machine)
}

// recoverAdoptedNode checks with the cluster's talosconfig whether the node
// already runs the machine config (Apply succeeded but the process crashed
// before recording the hash annotation). On success it records the hash and
// reports recovery; when the talosconfig secret is missing or the node does
// not answer either, recovery simply did not happen.
func (r *DockerTalosReconciler) recoverAdoptedNode(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	machine *clusterv1.Machine,
	containerName string,
	address string,
	hash string,
) (bool, error) {
	clusterName, ok := machine.Labels[clusterv1.ClusterNameLabel]
	if !ok {
		return false, nil
	}

	talosConfig, err := r.clusterTalosConfig(ctx, machine.Namespace, clusterName)
	if err != nil {
		// CABPT has not produced the talosconfig secret yet; the node
		// cannot be adopted, keep waiting.
		//nolint:nilerr // a missing talosconfig is an expected wait, not an error
		return false, nil
	}

	err = r.Talos.ProbeAuthenticated(ctx, containerName, address, talosConfig)
	if err != nil {
		// Node does not answer mTLS either: still booting.
		//nolint:nilerr // an unreachable node is an expected wait, not an error
		return false, nil
	}

	// The node runs the config; complete the interrupted adoption.
	err = r.recordAppliedHash(ctx, dockerMachine, hash)
	if err != nil {
		return false, err
	}

	logging.FromContext(ctx).Info("recovered adoption after unrecorded apply",
		zap.String("machine", dockerMachine.Name),
		zap.String("namespace", dockerMachine.Namespace),
		zap.String("cluster", clusterName),
		zap.String("configSHA", hash),
	)

	return true, nil
}

// clusterTalosConfig reads the cluster's talosconfig (CABPT secret
// "<cluster>-talosconfig", key "talosconfig").
func (r *DockerTalosReconciler) clusterTalosConfig(
	ctx context.Context,
	namespace string,
	clusterName string,
) ([]byte, error) {
	secret := &corev1.Secret{}
	key := client.ObjectKey{
		Namespace: namespace,
		Name:      clusterName + dockerTalosConfigSecretSuffix,
	}

	err := r.Get(ctx, key, secret)
	if err != nil {
		return nil, fmt.Errorf("failed to get talosconfig secret %s: %w", key, err)
	}

	data, ok := secret.Data[dockerTalosConfigSecretKey]
	if !ok || len(data) == 0 {
		return nil, fmt.Errorf("%w: key %q in secret %s",
			ErrValueNotFoundInSecret, dockerTalosConfigSecretKey, key)
	}

	return data, nil
}

// ensureBootstrapped patches spec.bootstrapped and spec.providerID so
// upstream CAPD skips its cloud-init exec branch and the CAPI machine
// controller publishes addresses (TCCP's etcd bootstrap needs them; the
// machine controller only copies addresses once the infra machine carries a
// providerID). The CAPD-visible status is completed by markAdopted, and the
// workload Node's providerID — which CAPD normally stamps after
// ControlPlaneInitialized but skips once providerID is set — is patched by
// patchNodeProviderID.
//
// Control plane machines wait for CAPD to have written the load balancer
// configuration first: once providerID is set, CAPD's providerID early
// return skips its haproxy backend configuration write.
func (r *DockerTalosReconciler) ensureBootstrapped(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	machine *clusterv1.Machine,
) (ctrl.Result, error) {
	_, isControlPlane := dockerMachine.Labels[clusterv1.MachineControlPlaneLabel]
	if isControlPlane && !dockerMachine.Status.LoadBalancerConfigured {
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	//nolint:staticcheck // SA1019: deprecated upstream, still the CAPD skip switch
	if dockerMachine.Spec.Bootstrapped {
		// Already adopted: heal status that a concurrent CAPD reconcile
		// (or a stale-cache write of ours) flipped back to failure.
		if !r.adoptedConditionsHealthy(dockerMachine) {
			return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, r.markAdopted(ctx, dockerMachine)
		}

		return r.patchNodeProviderID(ctx, dockerMachine, machine)
	}

	updated := dockerMachine.DeepCopy()
	//nolint:staticcheck // SA1019: Bootstrapped is deprecated upstream but is
	// the only CAPD-side switch to skip its kubeadm cloud-init exec.
	updated.Spec.Bootstrapped = true

	if updated.Spec.ProviderID == nil {
		// Same format as CAPD's externalMachine.ProviderID().
		providerID := dockerProviderIDPrefix + machine.Name
		updated.Spec.ProviderID = &providerID
	}

	// Spec patch: unblocks upstream CAPD's cloud-init skip branch.
	err := r.Patch(ctx, updated, client.MergeFrom(dockerMachine))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to patch DockerMachine bootstrapped: %w", err)
	}

	return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, r.markAdopted(ctx, dockerMachine)
}

// markAdopted completes the CAPD-visible status once the machine config is
// applied and spec.bootstrapped is set: upstream CAPD then skips its cloud-init
// exec and publishes container addresses, but defers Status.Ready and the
// Ready/BootstrapExecSucceeded conditions until after ControlPlaneInitialized
// (a kubeadm-flow ordering that would deadlock a Talos first control plane:
// TCCP cannot bootstrap etcd until the CAPI Machine has addresses, which the
// machine controller only publishes when the infra machine is Ready).
// providerID stays untouched so CAPD still runs its post-init Node
// providerID patch.
func (r *DockerTalosReconciler) markAdopted(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
) error {
	updated := dockerMachine.DeepCopy()
	updated.Status.Ready = true
	adopted := metav1.Condition{
		Status: metav1.ConditionTrue,
		Reason: dockerTalosReasonConfigApplied,
	}

	if adopted.LastTransitionTime.IsZero() {
		adopted.LastTransitionTime = metav1.NewTime(time.Now())
	}

	applyStatus(&updated.Status, dockerReadyCondition, adopted)
	applyStatus(&updated.Status, dockerBootstrapExecCondition, adopted)
	applyStatus(&updated.Status, DockerTalosConfigAppliedCondition, adopted)

	err := r.Status().Patch(ctx, updated, client.MergeFrom(dockerMachine))
	if err != nil {
		return fmt.Errorf("failed to patch DockerMachine adoption status: %w", err)
	}

	return nil
}

// adoptedConditionsHealthy reports whether the adopted machine's status
// still reflects the successful adoption.
func (r *DockerTalosReconciler) adoptedConditionsHealthy(
	dockerMachine *infrav1.DockerMachine,
) bool {
	if !dockerMachine.Status.Ready {
		return false
	}

	readyCond := dtConditionOn(dockerMachine, dockerReadyCondition)
	execCond := dtConditionOn(dockerMachine, dockerBootstrapExecCondition)
	appliedCond := dtConditionOn(dockerMachine, DockerTalosConfigAppliedCondition)

	return readyCond != nil && readyCond.Status == corev1.ConditionTrue &&
		execCond != nil && execCond.Status == corev1.ConditionTrue &&
		appliedCond != nil && appliedCond.Status == corev1.ConditionTrue
}

// patchNodeProviderID stamps the workload Node's spec.providerID — the
// task CAPD's CloudProviderNodePatch performs for non-adopted machines after
// ControlPlaneInitialized, but which its providerID early-return skips for
// machines we adopted. Without it the CAPI machine controller cannot link
// the Machine to its Node. Idempotent; requeues until the workload API is
// reachable and the Node exists.
//
// NOTE: the workload client dials the DockerCluster's control plane
// endpoint, an IP on the docker bridge network. On macOS hosts (docker in
// a VM) bridge IPs are not host-routed, so a host-binary `make run` cannot
// reach them; the supported local topology is kommodity in a container on
// the kind network (compose dev mode), per PLA-8374.
func (r *DockerTalosReconciler) patchNodeProviderID(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	machine *clusterv1.Machine,
) (ctrl.Result, error) {
	if r.ClusterCache == nil || dockerMachine.Spec.ProviderID == nil {
		return ctrl.Result{}, nil
	}

	clusterName, ok := machine.Labels[clusterv1.ClusterNameLabel]
	if !ok {
		return ctrl.Result{}, nil
	}

	remoteClient, err := r.ClusterCache.GetClient(ctx, client.ObjectKey{
		Namespace: machine.Namespace,
		Name:      clusterName,
	})
	if err != nil {
		// Workload cluster not reachable yet (pre-init or LB warming).
		//nolint:nilerr // an unreachable workload cluster is an expected requeue, not an error
		return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
	}

	node := &corev1.Node{}

	err = remoteClient.Get(ctx, client.ObjectKey{Name: machine.Name}, node)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Node registration follows kubelet start; keep waiting.
			return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
		}

		return ctrl.Result{}, fmt.Errorf("failed to get workload Node %s: %w", machine.Name, err)
	}

	if node.Spec.ProviderID == *dockerMachine.Spec.ProviderID {
		return ctrl.Result{}, nil
	}

	node.Spec.ProviderID = *dockerMachine.Spec.ProviderID

	err = remoteClient.Update(ctx, node)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to patch Node providerID: %w", err)
	}

	return ctrl.Result{}, nil
}

// dtConditionOn finds a legacy condition on a DockerMachine.
func dtConditionOn(dockerMachine *infrav1.DockerMachine, condType string) *clusterv1.Condition {
	for i := range dockerMachine.Status.Conditions {
		if string(dockerMachine.Status.Conditions[i].Type) == condType {
			return &dockerMachine.Status.Conditions[i]
		}
	}

	return nil
}

// recordAppliedHash persists the applied-config hash annotation.
func (r *DockerTalosReconciler) recordAppliedHash(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	hash string,
) error {
	updated := dockerMachine.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}

	updated.Annotations[DockerTalosAppliedConfigSHAAnnotation] = hash

	err := r.Patch(ctx, updated, client.MergeFrom(dockerMachine))
	if err != nil {
		return fmt.Errorf("failed to record applied config hash: %w", err)
	}

	return nil
}

// markWaiting records the condition and requeues with the fixed backoff.
func (r *DockerTalosReconciler) markWaiting(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	reason string,
	message string,
) (ctrl.Result, error) {
	err := r.applyCondition(ctx, dockerMachine, metav1.Condition{
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: dockerTalosRequeueAfter}, nil
}

// markApplyFailed records the failure condition and requeues with the error
// so the controller surfaces it.
func (r *DockerTalosReconciler) markApplyFailed(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	applyErr error,
) (ctrl.Result, error) {
	err := r.applyCondition(ctx, dockerMachine, metav1.Condition{
		Status:  metav1.ConditionFalse,
		Reason:  dockerTalosReasonApplyFailed,
		Message: applyErr.Error(),
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, fmt.Errorf("failed to apply Talos machine configuration: %w", applyErr)
}

// applyCondition persists a TalosConfigApplied condition on the DockerMachine.
func (r *DockerTalosReconciler) applyCondition(
	ctx context.Context,
	dockerMachine *infrav1.DockerMachine,
	condition metav1.Condition,
) error {
	if condition.LastTransitionTime.IsZero() {
		condition.LastTransitionTime = metav1.NewTime(time.Now())
	}

	updated := dockerMachine.DeepCopy()
	applyStatus(&updated.Status, DockerTalosConfigAppliedCondition, condition)

	err := r.Status().Patch(ctx, updated, client.MergeFrom(dockerMachine))
	if err != nil {
		return fmt.Errorf("failed to patch DockerMachine condition: %w", err)
	}

	return nil
}

// bootstrapData reads the Talos machine configuration from the Machine's
// bootstrap data secret (CABPT writes a single "value" key).
func (r *DockerTalosReconciler) bootstrapData(ctx context.Context, machine *clusterv1.Machine) ([]byte, error) {
	secret := &corev1.Secret{}
	key := client.ObjectKey{
		Namespace: machine.Namespace,
		Name:      *machine.Spec.Bootstrap.DataSecretName,
	}

	err := r.Get(ctx, key, secret)
	if err != nil {
		return nil, fmt.Errorf("failed to get bootstrap secret %s: %w", key, err)
	}

	data, ok := secret.Data["value"]
	if !ok || len(data) == 0 {
		return nil, ErrValueNotFoundInSecret
	}

	return data, nil
}

// applyStatus upserts a condition on a DockerMachine's legacy conditions list.
func applyStatus(status *infrav1.DockerMachineStatus, condType string, condition metav1.Condition) {
	converted := clusterv1.Condition{
		Type:               clusterv1.ConditionType(condType),
		Status:             corev1.ConditionStatus(condition.Status),
		Reason:             condition.Reason,
		Message:            condition.Message,
		Severity:           clusterv1.ConditionSeverityNone,
		LastTransitionTime: condition.LastTransitionTime,
	}

	if status.Conditions == nil {
		status.Conditions = clusterv1.Conditions{converted}

		return
	}

	for conditionIndex, existing := range status.Conditions {
		if existing.Type == converted.Type {
			if existing.Status == converted.Status {
				// Keep the original transition time when the
				// status has not changed.
				converted.LastTransitionTime = existing.LastTransitionTime
			}

			status.Conditions[conditionIndex] = converted

			return
		}
	}

	status.Conditions = append(status.Conditions, converted)
}

// configSHA returns the hex SHA-256 of the machine configuration.
func configSHA(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// talosMaintenanceClient is the production TalosMaintenanceClient: insecure
// gRPC to a maintenance-mode node, mirroring the byot provider's adoption
// seam (no PKI exists before the first apply). When the node's network is
// unreachable directly (kommodity on the host, containers in a VM), traffic
// is bridged through a helper container in the machine's netns.
type talosMaintenanceClient struct {
	dialer *bridgedMaintenanceDialer
}

// NewTalosMaintenanceClient creates the production maintenance-API client.
func NewTalosMaintenanceClient() (TalosMaintenanceClient, error) {
	cli, err := newDockerEnvClient()
	if err != nil {
		return nil, err
	}

	return &talosMaintenanceClient{dialer: &bridgedMaintenanceDialer{runtime: cli}}, nil
}

// Probe verifies the maintenance API answers by requesting its version.
func (t *talosMaintenanceClient) Probe(ctx context.Context, containerName string, address string) error {
	client, err := t.dial(ctx, containerName, address)
	if err != nil {
		return err
	}

	defer client.Close() //nolint:errcheck // probe only; close failure is not actionable

	probeCtx, cancel := context.WithTimeout(ctx, dockerTalosProbeTimeout)
	defer cancel()

	_, err = client.Version(probeCtx)
	if err != nil {
		return fmt.Errorf("maintenance API probe failed: %w", err)
	}

	return nil
}

// ProbeAuthenticated verifies the node's apid answers with the cluster's
// talosconfig credentials (mTLS): the recovery check for a node that has
// already left maintenance mode and no longer answers the insecure probe.
func (t *talosMaintenanceClient) ProbeAuthenticated(ctx context.Context,
	containerName string, address string, talosConfig []byte) error {
	parsed, err := clientconfig.FromBytes(talosConfig)
	if err != nil {
		return fmt.Errorf("failed to parse talosconfig: %w", err)
	}

	bridge := maintenanceDialerOption{dialer: t.dialer, containerRef: containerName}

	client, err := talosclient.New(ctx,
		talosclient.WithConfig(parsed),
		talosclient.WithEndpoints(address),
		talosclient.WithGRPCDialOptions(bridge.grpcDialOption()),
	)
	if err != nil {
		return fmt.Errorf("failed to create authenticated Talos client for %s: %w", address, err)
	}

	defer client.Close() //nolint:errcheck // probe only; close failure is not actionable

	probeCtx, cancel := context.WithTimeout(ctx, dockerTalosProbeTimeout)
	defer cancel()

	_, err = client.Version(probeCtx)
	if err != nil {
		return fmt.Errorf("authenticated Talos probe failed: %w", err)
	}

	return nil
}

// Apply sends the machine configuration with ApplyConfiguration in AUTO mode.
func (t *talosMaintenanceClient) Apply(
	ctx context.Context,
	containerName string,
	address string,
	config []byte,
) error {
	client, err := t.dial(ctx, containerName, address)
	if err != nil {
		return err
	}

	defer client.Close() //nolint:errcheck // apply failure already surfaced

	applyCtx, cancel := context.WithTimeout(ctx, dockerTalosApplyTimeout)
	defer cancel()

	_, err = client.ApplyConfiguration(applyCtx, &machineapi.ApplyConfigurationRequest{
		Data: config,
		Mode: machineapi.ApplyConfigurationRequest_AUTO,
	})
	if err != nil {
		return fmt.Errorf("failed to apply machine configuration on %s: %w", address, err)
	}

	return nil
}

// dial opens an insecure client to the maintenance endpoint. SkipVerify is
// required: maintenance mode serves a self-signed cert with no shared PKI.
// The bridged dial option routes traffic through the machine's netns when
// the container network is unreachable directly.
func (t *talosMaintenanceClient) dial(
	ctx context.Context,
	containerName string,
	address string,
) (*talosclient.Client, error) {
	//nolint:gosec // G402: maintenance mode has no PKI material; apply must skip verification.
	tlsConfig := &tls.Config{InsecureSkipVerify: true}

	bridge := maintenanceDialerOption{dialer: t.dialer, containerRef: containerName}

	client, err := talosclient.New(ctx,
		talosclient.WithTLSConfig(tlsConfig),
		talosclient.WithEndpoints(address),
		talosclient.WithGRPCDialOptions(bridge.grpcDialOption()),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Talos maintenance client for %s: %w", address, err)
	}

	return client, nil
}
