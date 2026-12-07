// Package v1alpha1 is the k8s.kommodity.io API group.
package v1alpha1

import "k8s.io/apimachinery/pkg/runtime/schema"

const (
	// GroupName is the Kommodity-owned API group, the first of its kind.
	GroupName = "k8s.kommodity.io"
	// Version is the served version of the group.
	Version = "v1alpha1"
)

// GroupVersion identifies the group/version served by the ClusterInfo CRD.
//
//nolint:gochecknoglobals // the standard k8s API-group idiom
var GroupVersion = schema.GroupVersion{Group: GroupName, Version: Version}

// SchemeGroupVersion is the legacy-style alias used by scheme builders.
//
//nolint:gochecknoglobals // the standard k8s API-group idiom
var SchemeGroupVersion = GroupVersion
