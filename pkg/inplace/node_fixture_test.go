package inplace_test

import (
	"context"

	bootstrapinplace "github.com/siderolabs/cluster-api-bootstrap-provider-talos/pkg/inplace"
)

// fakeNode is a node that takes a configuration. A call to a method that is not here panics.
type fakeNode struct {
	bootstrapinplace.NodeClient

	version  string
	applyErr error
	applied  int
}

func (n *fakeNode) Version(context.Context) (string, error) { return n.version, nil }

func (n *fakeNode) PlanConfig(context.Context, []byte) (bootstrapinplace.ConfigPlan, error) {
	return bootstrapinplace.ConfigPlan{}, nil
}

func (n *fakeNode) ApplyConfig(context.Context, []byte, bool) error {
	if n.applyErr == nil {
		n.applied++
	}

	return n.applyErr
}

func (n *fakeNode) BootID(context.Context) (string, error) { return "boot-1", nil }

func (n *fakeNode) Close() error { return nil }
