//nolint:testpackage // white-box tests exercise unexported CRD handling
package provider

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testCRDName      = "machinepools.cluster.x-k8s.io"
	testKind         = "MachinePool"
	testOldVersion   = "v1beta1"
	testNewVersion   = "v1beta2"
	testPollInterval = time.Millisecond
	testLongTimeout  = 10 * time.Second
	testShortTimeout = 50 * time.Millisecond
)

func TestStripDeprecatedVersions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		group string
		want  []string
	}{
		{name: "core CAPI group keeps them", group: "cluster.x-k8s.io", want: []string{testOldVersion, testNewVersion}},
		{
			name:  "CAPI provider group keeps them",
			group: "infrastructure.cluster.x-k8s.io",
			want:  []string{testOldVersion, testNewVersion},
		},
		{name: "other group drops them", group: "network.azure.com", want: []string{testNewVersion}},
		{name: "similar suffix drops them", group: "notcluster.x-k8s.io", want: []string{testNewVersion}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			crd := testCRD(false)
			crd.Spec.Group = test.group
			crd.Spec.Versions[0].Deprecated = true
			obj := toUnstructured(t, crd)

			require.NoError(t, stripDeprecatedVersions(context.Background(), obj))

			stripped := &apiextensionsv1.CustomResourceDefinition{}
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, stripped))

			got := make([]string, 0, len(stripped.Spec.Versions))
			for _, version := range stripped.Spec.Versions {
				got = append(got, version.Name)
			}

			assert.Equal(t, test.want, got)
		})
	}
}

func TestWaitForCRDsWaitsForSlowCRD(t *testing.T) {
	t.Parallel()

	const (
		// The CRD becomes Established on this read of it.
		establishedOnRead = 3
		// Its new version appears on this discovery call.
		discoveredOnCall = 4
	)

	var reads atomic.Int32

	client := fakeCRDClient(func() (*unstructured.Unstructured, error) {
		read := reads.Add(1)
		if read == 1 {
			return nil, apierrors.NewServiceUnavailable("starting")
		}

		return toUnstructured(t, testCRD(read >= establishedOnRead)), nil
	})

	discovery := &fakeDiscovery{respond: func(call int) ([]string, error) {
		assert.GreaterOrEqual(t, reads.Load(), int32(establishedOnRead),
			"discovery must not be trusted before the CRD is Established")

		switch {
		case call == 1:
			return nil, apierrors.NewServiceUnavailable("starting")
		case call < discoveredOnCall:
			// What an existing database serves: the same kind, in the
			// previous release's version only.
			return []string{testOldVersion}, nil
		default:
			// An unrelated group failing does not matter.
			return []string{testOldVersion, testNewVersion}, apierrors.NewServiceUnavailable("other group")
		}
	}}

	err := newCRDWaiter(client, discovery, []string{testCRDName}).
		wait(context.Background(), testPollInterval, testLongTimeout)
	require.NoError(t, err)
	assert.Equal(t, establishedOnRead, int(reads.Load()))
	assert.Equal(t, discoveredOnCall, discovery.calls)
}

func TestWaitForCRDsIsBounded(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		established bool
		want        string
	}{
		{name: "never established", established: false, want: "not established: [" + testCRDName + "]"},
		{
			name:        "new version never discovered",
			established: true,
			want:        "not in discovery: [cluster.x-k8s.io/" + testNewVersion + ", Kind=" + testKind + "]",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			client := fakeCRDClient(func() (*unstructured.Unstructured, error) {
				return toUnstructured(t, testCRD(test.established)), nil
			})
			discovery := &fakeDiscovery{respond: func(int) ([]string, error) {
				return []string{testOldVersion}, nil
			}}

			err := newCRDWaiter(client, discovery, []string{testCRDName}).
				wait(context.Background(), testPollInterval, testShortTimeout)
			require.ErrorIs(t, err, ErrCRDsNotReady)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.ErrorContains(t, err, test.want)
		})
	}
}

// fakeDiscovery serves testKind in the versions respond returns.
type fakeDiscovery struct {
	calls   int
	respond func(call int) ([]string, error)
}

func (f *fakeDiscovery) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	f.calls++
	versions, err := f.respond(f.calls)

	lists := make([]*metav1.APIResourceList, 0, len(versions))
	for _, version := range versions {
		lists = append(lists, &metav1.APIResourceList{
			GroupVersion: capiGroup + "/" + version,
			APIResources: []metav1.APIResource{{Name: "machinepools", Kind: testKind}},
		})
	}

	return nil, lists, err
}

func fakeCRDClient(get func() (*unstructured.Unstructured, error)) *fake.FakeDynamicClient {
	client := fake.NewSimpleDynamicClient(runtime.NewScheme())
	client.PrependReactor("get", "customresourcedefinitions",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			crd, err := get()

			return true, crd, err
		})

	return client
}

// testCRD serves testKind in both versions.
func testCRD(established bool) *apiextensionsv1.CustomResourceDefinition {
	status := apiextensionsv1.ConditionFalse
	if established {
		status = apiextensionsv1.ConditionTrue
	}

	return &apiextensionsv1.CustomResourceDefinition{
		APIVersion: apiextensionsv1.SchemeGroupVersion.String(),
		Kind:       "CustomResourceDefinition",
		Name:       testCRDName,
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: capiGroup,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: testKind},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: testOldVersion, Served: true},
				{Name: testNewVersion, Served: true, Storage: true},
			},
		},
		Status: apiextensionsv1.CustomResourceDefinitionStatus{
			Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
				{Type: apiextensionsv1.Established, Status: status},
			},
		},
	}
}

func toUnstructured(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) *unstructured.Unstructured {
	t.Helper()

	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd)
	require.NoError(t, err)

	return &unstructured.Unstructured{Object: object}
}

func TestLoadRetriesOnConflict(t *testing.T) {
	t.Parallel()

	const conflicts = 2

	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), toUnstructured(t, testCRD(true)))
	updates := 0

	client.PrependReactor("update", "customresourcedefinitions",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			updates++
			if updates <= conflicts {
				return true, nil, apierrors.NewConflict(crdGVR().GroupResource(), testCRDName, nil)
			}

			return false, nil, nil
		})

	require.NoError(t, (&Cache{}).load(context.Background(), client, crdGVR(), toUnstructured(t, testCRD(true))))
	assert.Equal(t, conflicts+1, updates)
}
