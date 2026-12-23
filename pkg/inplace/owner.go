package inplace

import (
	"context"
	"fmt"

	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

const (
	// UpgradeStrategyAnnotation on a TalosControlPlane or MachineDeployment selects how its machines are updated.
	UpgradeStrategyAnnotation = "kommodity.io/upgrade-strategy"
	// UpgradeStrategyInPlace updates machines in place and never replaces them for such a change.
	UpgradeStrategyInPlace = "InPlace"
	// UpgradeStrategyReplace is the behaviour without the annotation.
	UpgradeStrategyReplace = "Replace"
	// AllowSchematicChangeAnnotation set to "true" accepts an installer with another schematic than a node runs.
	AllowSchematicChangeAnnotation = "kommodity.io/allow-schematic-change"

	annotationTrue = "true"

	kindTalosControlPlane = "TalosControlPlane"
	kindMachineDeployment = "MachineDeployment"
	kindMachineSet        = "MachineSet"
)

// owner is the TalosControlPlane or MachineDeployment that decides about a machine. Without one, all fields are empty.
type owner struct {
	annotations map[string]string
	// deployment is set when the owner is a MachineDeployment.
	deployment *clusterv1.MachineDeployment
}

func (o owner) strategy() string {
	return o.annotations[UpgradeStrategyAnnotation]
}

// wantsInPlace reports whether the owner opted in. A value that is not known counts as opted in, and checkStrategy
// refuses it. Treating a typing error as Replace would delete servers.
func (o owner) wantsInPlace() bool {
	strategy := o.strategy()

	return strategy != "" && strategy != UpgradeStrategyReplace
}

func (o owner) checkStrategy() error {
	if o.strategy() == UpgradeStrategyInPlace {
		return nil
	}

	return refuse(ErrUnknownStrategy, "annotation %s has the value %q: set it to %s or %s",
		UpgradeStrategyAnnotation, o.strategy(), UpgradeStrategyInPlace, UpgradeStrategyReplace)
}

func (o owner) allowsSchematicChange() bool {
	return o.annotations[AllowSchematicChangeAnnotation] == annotationTrue
}

// ownerOf finds the TalosControlPlane or MachineDeployment above a Machine or MachineSet.
func (c *Client) ownerOf(ctx context.Context, object metav1.Object) (owner, error) {
	reference := metav1.GetControllerOf(object)
	if reference == nil {
		return owner{}, nil
	}

	key := types.NamespacedName{Namespace: object.GetNamespace(), Name: reference.Name}

	switch reference.Kind {
	case kindTalosControlPlane:
		controlPlane := &controlplanev1.TalosControlPlane{}

		err := c.client.Get(ctx, key, controlPlane)
		if err != nil {
			return owner{}, fmt.Errorf("failed to read control plane %s: %w", key, err)
		}

		return owner{annotations: controlPlane.Annotations}, nil
	case kindMachineSet:
		machineSet := &clusterv1.MachineSet{}

		err := c.client.Get(ctx, key, machineSet)
		if err != nil {
			return owner{}, fmt.Errorf("failed to read machine set %s: %w", key, err)
		}

		return c.ownerOf(ctx, machineSet)
	case kindMachineDeployment:
		deployment := &clusterv1.MachineDeployment{}

		err := c.client.Get(ctx, key, deployment)
		if err != nil {
			return owner{}, fmt.Errorf("failed to read machine deployment %s: %w", key, err)
		}

		return owner{annotations: deployment.Annotations, deployment: deployment}, nil
	default:
		return owner{}, nil
	}
}

// ignoreNotFound is for a parent that is being deleted together with its machines.
func ignoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}

	return err
}
