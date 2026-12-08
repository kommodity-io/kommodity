package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ClusterInfoKind is the kind served by the clusterinfos.k8s.kommodity.io CRD.
const ClusterInfoKind = "ClusterInfo"

// ClusterInfo mirrors one CAPI Cluster's non-secret public API facts in its
// Status. One per Cluster, in the Cluster's namespace, ownerReference-GC'd.
type ClusterInfo struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitzero"`

	Spec   ClusterInfoSpec   `json:"spec,omitzero"`
	Status ClusterInfoStatus `json:"status,omitzero"`
}

// ClusterInfoSpec is empty: the resource is a pure observed mirror.
type ClusterInfoSpec struct{}

// ClusterInfoStatus holds the observed facts, empty when unknown.
type ClusterInfoStatus struct {
	APIServer         string            `json:"apiServer,omitempty"`
	CACertificate     string            `json:"caCertificate,omitempty"`
	OIDCAudience      string            `json:"oidcAudience,omitempty"`
	KubernetesVersion string            `json:"kubernetesVersion,omitempty"`
	ObservedGeneration int64            `json:"observedGeneration,omitempty"`
	Conditions        []metav1.Condition `json:"conditions,omitempty"`
}

// ClusterInfoList is the list type of ClusterInfo.
type ClusterInfoList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`

	Items []ClusterInfo `json:"items"`
}

// addKnownTypes registers the group's types with the scheme.
func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, &ClusterInfo{}, &ClusterInfoList{})

	metav1.AddToGroupVersion(scheme, GroupVersion)

	return nil
}

var (
	// SchemeBuilder registers the group's types with a scheme.
	//
	//nolint:gochecknoglobals // the standard k8s API-group idiom
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	// AddToScheme registers the k8s.kommodity.io/v1alpha1 types with a scheme.
	//
	//nolint:gochecknoglobals // the standard k8s API-group idiom
	AddToScheme = SchemeBuilder.AddToScheme
)
