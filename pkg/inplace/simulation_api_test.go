//nolint:cyclop,lll,wrapcheck,forcetypeassert,contextcheck,err113,errchkjson,prealloc,funlen // A stand-in for an API server: errors become responses, and objects are JSON maps.
package inplace_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apiextensions-apiserver/pkg/controller/openapi/builder"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured/unstructuredscheme"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/yaml"
)

const (
	applyPatchType = "application/apply-patch+yaml"

	eventAdded    = "ADDED"
	eventModified = "MODIFIED"
	eventDeleted  = "DELETED"

	verbGet    = "get"
	verbList   = "list"
	verbWatch  = "watch"
	verbCreate = "create"
	verbUpdate = "update"
	verbPatch  = "patch"
	verbDelete = "delete"
)

// storedKind is a resource the simulated API server knows. It is shared by all simulations.
type storedKind struct {
	gvk        schema.GroupVersionKind
	resource   string
	singular   string
	namespaced bool
	status     bool
	definition *apiextensionsv1.CustomResourceDefinition
	structural *structuralschema.Structural
	validator  validation.SchemaValidator
	managers   map[string]*managedfields.FieldManager
	typed      func() any
	mutating   []string
	validating []string
	operations map[string][]admissionregistrationv1.OperationType
}

func (k *storedKind) gvr() schema.GroupVersionResource {
	return k.gvk.GroupVersion().WithResource(k.resource)
}

type nothingDefaulted struct{}

func (nothingDefaulted) Default(runtime.Object) {}

// storedKinds reads the CRDs and webhooks kommodity installs, with the core kinds its controllers use.
var storedKinds = sync.OnceValue(func() map[schema.GroupVersionResource]*storedKind { //nolint:gochecknoglobals // Read once.
	kinds := map[schema.GroupVersionResource]*storedKind{}

	add := func(kind *storedKind, converter managedfields.TypeConverter) {
		kind.managers = map[string]*managedfields.FieldManager{}

		for _, subresource := range []string{"", statusField} {
			reset := fieldpath.NewSet()
			if subresource == statusField {
				reset = fieldpath.NewSet(fieldpath.MakePathOrDie(metadataField), fieldpath.MakePathOrDie(specField))
			} else if kind.status {
				reset = fieldpath.NewSet(fieldpath.MakePathOrDie(statusField))
			}

			manager, err := managedfields.NewDefaultCRDFieldManager(converter,
				oneVersion{}, nothingDefaulted{}, unstructuredscheme.NewUnstructuredCreator(),
				kind.gvk, kind.gvk.GroupVersion(), subresource, map[fieldpath.APIVersion]fieldpath.Filter{
					fieldpath.APIVersion(kind.gvk.GroupVersion().String()): fieldpath.NewExcludeSetFilter(reset),
				})
			must(err)

			kind.managers[subresource] = manager
		}

		kinds[kind.gvr()] = kind
	}

	core := schema.GroupVersion{Version: coreVersion}
	deduced := managedfields.NewDeducedTypeConverter()

	for _, kind := range []*storedKind{
		{gvk: core.WithKind("Secret"), resource: "secrets", namespaced: true, typed: func() any { return corev1.Secret{} }},
		{gvk: core.WithKind("ConfigMap"), resource: "configmaps", namespaced: true, typed: func() any { return corev1.ConfigMap{} }},
		{gvk: core.WithKind("Event"), resource: "events", namespaced: true, typed: func() any { return corev1.Event{} }},
		{
			gvk: coordinationv1.SchemeGroupVersion.WithKind("Lease"), resource: "leases", namespaced: true,
			typed: func() any { return coordinationv1.Lease{} },
		},
		{gvk: core.WithKind("Namespace"), resource: "namespaces", typed: func() any { return corev1.Namespace{} }},
		{
			gvk:      apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition"),
			resource: "customresourcedefinitions",
		},
	} {
		add(kind, deduced)
	}

	for _, group := range []string{"capi", "talos", "hetzner"} {
		files, err := filepath.Glob(filepath.Join("..", "provider", "crds", group, "*.yaml"))
		must(err)

		for _, file := range files {
			content, err := os.ReadFile(file) //nolint:gosec // A file of this repository.
			must(err)

			definition := &apiextensionsv1.CustomResourceDefinition{}
			must(yaml.Unmarshal(content, definition))

			for index := range definition.Spec.Versions {
				if definition.Spec.Versions[index].Storage {
					kind, converter := customKind(definition, &definition.Spec.Versions[index])
					add(kind, converter)
				}
			}
		}
	}

	readWebhooks(kinds)

	return kinds
})

// oneVersion converts between the versions of a kind, of which the simulation has one.
type oneVersion struct{}

func (oneVersion) Convert(_ any, _ any, _ any) error { return nil }

func (oneVersion) ConvertToVersion(object runtime.Object, _ runtime.GroupVersioner) (runtime.Object, error) {
	return object, nil
}

func (oneVersion) ConvertFieldLabel(
	_ schema.GroupVersionKind, label string, value string,
) (string, string, error) {
	return label, value, nil
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func customKind(
	definition *apiextensionsv1.CustomResourceDefinition,
	version *apiextensionsv1.CustomResourceDefinitionVersion,
) (*storedKind, managedfields.TypeConverter) {
	kind := &storedKind{
		gvk:        schema.GroupVersionKind{Group: definition.Spec.Group, Version: version.Name, Kind: definition.Spec.Names.Kind},
		resource:   definition.Spec.Names.Plural,
		singular:   definition.Spec.Names.Singular,
		namespaced: definition.Spec.Scope == apiextensionsv1.NamespaceScoped,
		status:     version.Subresources != nil && version.Subresources.Status != nil,
		definition: definition,
	}

	internal := &apiextensions.JSONSchemaProps{}
	must(apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		version.Schema.OpenAPIV3Schema, internal, nil))

	var err error

	kind.structural, err = structuralschema.NewStructural(internal)
	must(err)

	kind.validator, _, err = validation.NewSchemaValidator(internal)
	must(err)

	specification, err := builder.BuildOpenAPIV3(definition, version.Name, builder.Options{})
	must(err)

	converter, err := managedfields.NewTypeConverter(specification.Components.Schemas, false)
	must(err)

	return kind, converter
}

func readWebhooks(kinds map[schema.GroupVersionResource]*storedKind) {
	files, err := filepath.Glob(filepath.Join("..", "provider", "webhooks", "ca[bcp]*.yaml"))
	must(err)

	for _, file := range files {
		content, err := os.ReadFile(file) //nolint:gosec // A file of this repository.
		must(err)

		for document := range bytes.SplitSeq(content, []byte("\n---\n")) {
			configuration := &admissionregistrationv1.ValidatingWebhookConfiguration{}
			must(yaml.Unmarshal(document, configuration))

			for _, webhook := range configuration.Webhooks {
				for _, rule := range webhook.Rules {
					addWebhook(kinds, configuration.Kind, webhook, rule)
				}
			}
		}
	}
}

func addWebhook(
	kinds map[schema.GroupVersionResource]*storedKind,
	configuration string,
	webhook admissionregistrationv1.ValidatingWebhook,
	rule admissionregistrationv1.RuleWithOperations,
) {
	for _, kind := range kinds {
		if kind.definition == nil || !slices.Contains(rule.APIGroups, kind.gvk.Group) ||
			!slices.Contains(rule.APIVersions, kind.gvk.Version) || !slices.Contains(rule.Resources, kind.resource) {
			continue
		}

		path := *webhook.ClientConfig.Service.Path

		if kind.operations == nil {
			kind.operations = map[string][]admissionregistrationv1.OperationType{}
		}

		kind.operations[path] = rule.Operations

		if configuration == "MutatingWebhookConfiguration" {
			kind.mutating = append(kind.mutating, path)
		} else {
			kind.validating = append(kind.validating, path)
		}
	}
}

func simulationMapper() meta.RESTMapper {
	var versions []schema.GroupVersion
	for resource := range storedKinds() {
		versions = append(versions, resource.GroupVersion())
	}

	mapper := meta.NewDefaultRESTMapper(versions)

	for resource, kind := range storedKinds() {
		scope := meta.RESTScope(meta.RESTScopeRoot)
		if kind.namespaced {
			scope = meta.RESTScopeNamespace
		}

		singular := kind.singular
		if singular == "" {
			singular = strings.ToLower(kind.gvk.Kind)
		}

		mapper.AddSpecific(kind.gvk, resource, resource.GroupVersion().WithResource(singular), scope)
		// As the mapper made from discovery has it.
		mapper.Add(kind.gvk.GroupVersion().WithKind(kind.gvk.Kind+"List"), scope)
	}

	return mapper
}

// change is an entry of the history a watch reads.
type change struct {
	version  int64
	at       time.Time
	what     string
	resource schema.GroupVersionResource
	object   map[string]any
}

// simulatedAPI is the API server of the management cluster. It is an http.Handler, so the clients, informers and field
// ownership of the controllers are the real ones. It has the parts of the real server that the controllers depend on:
// defaulting, pruning and validation by the CRDs kommodity installs, server-side apply, the webhooks, optimistic
// locking, finalizers and owner references.
type simulatedAPI struct {
	mutex    sync.Mutex
	version  int64
	objects  map[schema.GroupVersionResource]map[types.NamespacedName]map[string]any
	history  []change
	changed  chan struct{}
	uids     int
	webhooks func() func(path string) http.Handler
	// observe is called under the lock for every write.
	observe func(actor string, what string, resource schema.GroupVersionResource, before map[string]any, after map[string]any)
	// unsupported are requests nobody planned for. They fail the simulation.
	unsupported []string
}

type (
	actorKey    struct{}
	watchLagKey struct{}
)

func newSimulatedAPI() *simulatedAPI {
	api := &simulatedAPI{
		version: 1000,
		objects: map[schema.GroupVersionResource]map[types.NamespacedName]map[string]any{},
		changed: make(chan struct{}),
	}

	for resource, kind := range storedKinds() {
		api.objects[resource] = map[types.NamespacedName]map[string]any{}

		if kind.definition != nil {
			definition, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&metav1.PartialObjectMetadata{
				APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition",
				Name: kind.definition.Name, Labels: kind.definition.Labels, ResourceVersion: "1",
			})
			must(err)

			resource := apiextensionsv1.SchemeGroupVersion.WithResource("customresourcedefinitions")
			if api.objects[resource] == nil {
				api.objects[resource] = map[types.NamespacedName]map[string]any{}
			}

			defer func() { api.objects[resource][types.NamespacedName{Name: kind.definition.Name}] = definition }()
		}
	}

	return api
}

// request is a parsed API request.
type apiRequest struct {
	*http.Request

	kind        *storedKind
	key         types.NamespacedName
	subresource string
	verb        string
	actor       string
}

func parseRequest(request *http.Request) (*apiRequest, error) {
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	parsed := &apiRequest{Request: request}
	parsed.actor, _ = request.Context().Value(actorKey{}).(string)

	var version schema.GroupVersion

	switch {
	case len(parts) > 2 && parts[0] == "api":
		version, parts = schema.GroupVersion{Version: parts[1]}, parts[2:]
	case len(parts) > 3 && parts[0] == "apis":
		version, parts = schema.GroupVersion{Group: parts[1], Version: parts[2]}, parts[3:]
	default:
		return nil, apierrors.NewBadRequest("unknown path " + request.URL.Path)
	}

	if len(parts) > 2 && parts[0] == "namespaces" {
		parsed.key.Namespace, parts = parts[1], parts[2:]
	}

	parsed.kind = storedKinds()[version.WithResource(parts[0])]
	if parsed.kind == nil {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: version.Group, Resource: parts[0]}, "")
	}

	if len(parts) > 1 {
		parsed.key.Name = parts[1]
	}

	if len(parts) > 2 {
		parsed.subresource = parts[2]
	}

	parsed.verb = map[string]string{
		http.MethodGet: verbGet, http.MethodPost: verbCreate, http.MethodPut: verbUpdate, http.MethodPatch: verbPatch,
		http.MethodDelete: verbDelete,
	}[request.Method]

	if parsed.verb == verbGet && parsed.key.Name == "" {
		parsed.verb = verbList
		if request.URL.Query().Get("watch") != "" {
			parsed.verb = verbWatch
		}
	}

	return parsed, nil
}

func (a *simulatedAPI) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	parsed, err := parseRequest(request)
	if err != nil {
		a.mutex.Lock()
		a.unsupported = append(a.unsupported, request.Method+" "+request.URL.String())
		a.mutex.Unlock()
		replyError(writer, err)

		return
	}

	if parsed.verb == verbWatch {
		if !refuseWatchList(writer, request) {
			a.watch(writer, parsed)
		}

		return
	}

	var result map[string]any

	if parsed.verb == verbGet || parsed.verb == verbList {
		result, err = a.read(parsed)
	} else {
		result, err = a.write(parsed)
	}

	if err != nil {
		replyError(writer, err)

		return
	}

	code := http.StatusOK
	if parsed.verb == verbCreate {
		code = http.StatusCreated
	}

	reply(writer, code, result)
}

func replyError(writer http.ResponseWriter, err error) {
	var known apierrors.APIStatus
	if !errors.As(err, &known) {
		known = apierrors.NewInternalError(err)
	}

	answer := known.Status()
	answer.TypeMeta = metav1.TypeMeta{Kind: statusKind, APIVersion: coreVersion}
	reply(writer, int(answer.Code), answer)
}

func onlyMetadata(request *http.Request) bool {
	return strings.Contains(request.Header.Get("Accept"), "as=PartialObjectMetadata")
}

func present(object map[string]any, metadataOnly bool) map[string]any {
	if !metadataOnly {
		return object
	}

	return map[string]any{
		"kind": "PartialObjectMetadata", "apiVersion": "meta.k8s.io/v1", metadataField: object[metadataField],
	}
}

type selector struct {
	labels labels.Selector
	name   string
}

func selectorOf(request *apiRequest) (selector, error) {
	query := request.URL.Query()

	parsed, err := labels.Parse(query.Get("labelSelector"))
	if err != nil {
		return selector{}, apierrors.NewBadRequest(err.Error())
	}

	fields := query.Get("fieldSelector")
	name, found := strings.CutPrefix(fields, "metadata.name=")

	if fields != "" && !found {
		return selector{}, apierrors.NewBadRequest("unsupported field selector " + fields)
	}

	return selector{labels: parsed, name: name}, nil
}

func (s selector) matches(object map[string]any, namespace string) bool {
	wrapped := &unstructured.Unstructured{Object: object}

	return (namespace == "" || wrapped.GetNamespace() == namespace) && (s.name == "" || s.name == wrapped.GetName()) &&
		s.labels.Matches(labels.Set(wrapped.GetLabels()))
}

func (a *simulatedAPI) read(request *apiRequest) (map[string]any, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	stored := a.objects[request.kind.gvr()]

	if request.verb == verbGet {
		object, found := stored[request.key]
		if !found {
			return nil, apierrors.NewNotFound(request.kind.gvr().GroupResource(), request.key.Name)
		}

		return present(object, onlyMetadata(request.Request)), nil
	}

	matching, err := selectorOf(request)
	if err != nil {
		return nil, err
	}

	items := []any{}

	for _, key := range sortedKeys(stored) {
		if matching.matches(stored[key], request.key.Namespace) {
			items = append(items, present(stored[key], onlyMetadata(request.Request)))
		}
	}

	apiVersion, kind := request.kind.gvk.ToAPIVersionAndKind()
	if onlyMetadata(request.Request) {
		apiVersion, kind = "meta.k8s.io/v1", "PartialObjectMetadata"
	}

	return map[string]any{
		"apiVersion": apiVersion, "kind": kind + "List", "items": items,
		metadataField: map[string]any{"resourceVersion": strconv.FormatInt(a.version, 10)},
	}, nil
}

func sortedKeys(objects map[types.NamespacedName]map[string]any) []types.NamespacedName {
	return slices.SortedFunc(maps.Keys(objects), func(left types.NamespacedName, right types.NamespacedName) int {
		return strings.Compare(left.String(), right.String())
	})
}

// watch streams the history from a version on. Every change arrives after the lag of the process that watches, which is
// how a cache gets stale.
func (a *simulatedAPI) watch(writer http.ResponseWriter, request *apiRequest) {
	matching, err := selectorOf(request)
	if err != nil {
		replyError(writer, err)

		return
	}

	lag, _ := request.Context().Value(watchLagKey{}).(func(resource string, version int64) time.Duration)
	metadataOnly := onlyMetadata(request.Request)
	from, _ := strconv.ParseInt(request.URL.Query().Get("resourceVersion"), 10, 64)
	encoder := json.NewEncoder(writer)
	next := 0

	startWatch(writer)

	for {
		a.mutex.Lock()
		history, changed := a.history, a.changed
		a.mutex.Unlock()

		for ; next < len(history); next++ {
			entry := history[next]
			if entry.version <= from || entry.resource != request.kind.gvr() ||
				!matching.matches(entry.object, request.key.Namespace) {
				continue
			}

			if lag != nil && !sleep(request.Context(), time.Until(entry.at.Add(lag(entry.resource.Resource, entry.version)))) {
				return
			}

			err := encoder.Encode(map[string]any{typeField: entry.what, "object": present(entry.object, metadataOnly)})
			if err != nil {
				return
			}
		}

		select {
		case <-changed:
		case <-request.Context().Done():
			return
		}
	}
}

// sleep waits in simulated time and reports whether the context is still alive.
func sleep(ctx context.Context, duration time.Duration) bool {
	if duration <= 0 {
		return ctx.Err() == nil
	}

	timer := time.NewTimer(duration)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func decodeObject(data []byte) (map[string]any, error) {
	object := map[string]any{}

	err := utiljson.Unmarshal(data, &object)
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}

	return object, nil
}

func (a *simulatedAPI) write(request *apiRequest) (map[string]any, error) {
	body := []byte{}

	if request.Body != nil {
		var err error

		body, err = io.ReadAll(request.Body)
		if err != nil {
			return nil, apierrors.NewBadRequest(err.Error())
		}
	}

	if request.verb == verbDelete {
		return a.delete(request, body)
	}

	// The webhooks of a request run without the lock, so another write can come in between. As in the real server a
	// patch is then computed again.
	for {
		a.mutex.Lock()
		before := a.objects[request.kind.gvr()][request.key]
		a.mutex.Unlock()

		after, err := a.desired(request, before, body)
		if err != nil {
			return nil, err
		}

		after, err = a.admit(request, before, after)
		if err != nil {
			return nil, err
		}

		stored, retry, err := a.store(request, before, after)
		if !retry {
			return stored, err
		}
	}
}

func fieldManagerOf(request *apiRequest) string {
	manager := request.URL.Query().Get("fieldManager")
	if manager == "" {
		manager, _, _ = strings.Cut(request.UserAgent(), "/")
	}

	if manager == "" {
		return "unknown"
	}

	return manager
}

// desired is the object a request asks for, before admission.
func (a *simulatedAPI) desired(request *apiRequest, before map[string]any, body []byte) (map[string]any, error) {
	resource := request.kind.gvr().GroupResource()
	contentType, _, _ := strings.Cut(request.Header.Get("Content-Type"), ";")
	apply := request.verb == verbPatch && contentType == applyPatchType

	if before == nil && (request.verb == verbUpdate || request.verb == verbPatch && !apply) {
		return nil, apierrors.NewNotFound(resource, request.key.Name)
	}

	var (
		after map[string]any
		err   error
	)

	switch {
	case apply:
		return a.apply(request, before, body)
	case request.verb == verbPatch:
		after, err = patched(request.kind, contentType, before, body)
	default:
		after, err = decodeObject(body)
	}

	if err != nil {
		return nil, err
	}

	after = normalized(request, before, after)

	live := &unstructured.Unstructured{Object: before}
	if before == nil {
		live = emptyObject(request.kind)
	}

	result, err := request.kind.managers[request.subresource].Update(live.DeepCopy(), &unstructured.Unstructured{Object: after},
		fieldManagerOf(request))
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}

	return result.(*unstructured.Unstructured).Object, nil
}

func emptyObject(kind *storedKind) *unstructured.Unstructured {
	empty := &unstructured.Unstructured{}
	empty.SetGroupVersionKind(kind.gvk)

	return empty
}

func patched(kind *storedKind, contentType string, before map[string]any, body []byte) (map[string]any, error) {
	original, err := json.Marshal(before)
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}

	var result []byte

	switch types.PatchType(contentType) { //nolint:exhaustive // The rest is an error.
	case types.MergePatchType:
		result, err = jsonpatch.MergePatch(original, body)
	case types.JSONPatchType:
		var patch jsonpatch.Patch

		patch, err = jsonpatch.DecodePatch(body)
		if err == nil {
			result, err = patch.Apply(original)
		}
	case types.StrategicMergePatchType:
		if kind.typed == nil {
			return nil, apierrors.NewGenericServerResponse(http.StatusUnsupportedMediaType, verbPatch,
				kind.gvr().GroupResource(), "", contentType, 0, false)
		}

		result, err = strategicpatch.StrategicMergePatch(original, body, kind.typed())
	default:
		err = fmt.Errorf("%w: %s", http.ErrNotSupported, contentType)
	}

	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}

	return decodeObject(result)
}

func (a *simulatedAPI) apply(request *apiRequest, before map[string]any, body []byte) (map[string]any, error) {
	applied, err := decodeObject(body)
	if err != nil {
		return nil, err
	}

	if request.kind.structural != nil {
		pruning.Prune(applied, request.kind.structural, true)
	}

	live := &unstructured.Unstructured{Object: before}

	if before == nil {
		if uid, _, _ := unstructured.NestedString(applied, metadataField, "uid"); uid != "" {
			return nil, apierrors.NewConflict(request.kind.gvr().GroupResource(), request.key.Name,
				errors.New("uid mismatch: the object does not exist"))
		}

		live = emptyObject(request.kind)
		live.SetName(request.key.Name)
		live.SetNamespace(request.key.Namespace)
	}

	result, err := request.kind.managers[request.subresource].Apply(live.DeepCopy(), &unstructured.Unstructured{Object: applied},
		fieldManagerOf(request), request.URL.Query().Get("force") == yes)
	if err != nil {
		return nil, err
	}

	return normalized(request, before, result.(*unstructured.Unstructured).Object), nil
}

// normalized removes what a request cannot set and fills in what the server sets.
func normalized(request *apiRequest, before map[string]any, after map[string]any) map[string]any {
	kind := request.kind
	apiVersion, name := kind.gvk.ToAPIVersionAndKind()

	if request.subresource == statusField && before != nil {
		version, _, _ := unstructured.NestedString(after, metadataField, "resourceVersion")
		fields, _, _ := unstructured.NestedSlice(after, metadataField, "managedFields")
		status, found := after[statusField]
		after = runtime.DeepCopyJSON(before)

		delete(after, statusField)

		if found {
			after[statusField] = status
		}

		setNested(after, version, metadataField, "resourceVersion")
		setNested(after, fields, metadataField, "managedFields")
	} else if kind.status {
		delete(after, statusField)

		if status, found := before[statusField]; found {
			after[statusField] = runtime.DeepCopyJSONValue(status)
		}
	}

	after["apiVersion"], after["kind"] = apiVersion, name

	if kind.structural != nil {
		pruning.Prune(after, kind.structural, true)
		defaulting.PruneNonNullableNullsWithoutDefaults(after, kind.structural)
		defaulting.Default(after, kind.structural)
	}

	wrapped := &unstructured.Unstructured{Object: after}

	if secret, found := after["stringData"].(map[string]any); found {
		data, _ := after["data"].(map[string]any)
		if data == nil {
			data = map[string]any{}
		}

		for key, value := range secret {
			encoded, _ := json.Marshal([]byte(value.(string)))
			data[key] = strings.Trim(string(encoded), `"`)
		}

		after["data"] = data

		delete(after, "stringData")
	}

	if request.kind.namespaced && wrapped.GetNamespace() == "" {
		wrapped.SetNamespace(request.key.Namespace)
	}

	return wrapped.Object
}

func setNested(object map[string]any, value any, path ...string) {
	must(unstructured.SetNestedField(object, runtime.DeepCopyJSONValue(value), path...))
}

// admit runs the webhooks kommodity installs, through the handlers its manager registered, and validates the result.
func (a *simulatedAPI) admit(request *apiRequest, before map[string]any, after map[string]any) (map[string]any, error) {
	if request.kind.definition == nil || request.subresource != "" {
		return after, nil
	}

	operation := admissionregistrationv1.Update
	if before == nil {
		operation = admissionregistrationv1.Create

		wrapped := &unstructured.Unstructured{Object: after}
		if wrapped.GetName() == "" && wrapped.GetGenerateName() != "" {
			a.mutex.Lock()
			a.uids++
			wrapped.SetName(fmt.Sprintf("%s%05d", wrapped.GetGenerateName(), a.uids))
			a.mutex.Unlock()
		}
	}

	for _, path := range slices.Concat(request.kind.mutating, request.kind.validating) {
		if !slices.Contains(request.kind.operations[path], operation) {
			continue
		}

		var err error

		after, err = a.callWebhook(request, path, admissionv1.Operation(operation), before, after)
		if err != nil {
			return nil, err
		}
	}

	problems := validation.ValidateCustomResource(nil, after, request.kind.validator)
	if len(problems) > 0 {
		return nil, apierrors.NewInvalid(request.kind.gvk.GroupKind(), request.key.Name, problems)
	}

	return after, nil
}

func (a *simulatedAPI) callWebhook(
	request *apiRequest,
	path string,
	operation admissionv1.Operation,
	before map[string]any,
	after map[string]any,
) (map[string]any, error) {
	gvk, gvr := request.kind.gvk, request.kind.gvr()
	review := &admissionv1.AdmissionReview{Request: &admissionv1.AdmissionRequest{
		UID:       "review",
		Kind:      metav1.GroupVersionKind{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind},
		Resource:  metav1.GroupVersionResource{Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource},
		Name:      request.key.Name,
		Namespace: request.key.Namespace,
		Operation: operation,
		Object:    runtime.RawExtension{Raw: encodeObject(after)},
	}}
	review.SetGroupVersionKind(admissionv1.SchemeGroupVersion.WithKind("AdmissionReview"))

	if before != nil {
		review.Request.OldObject = runtime.RawExtension{Raw: encodeObject(before)}
	}

	body, err := json.Marshal(review)
	must(err)

	var handler http.Handler
	if serving := a.webhooks(); serving != nil {
		handler = serving(path)
	}

	if handler == nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("failed calling webhook %s: %w", path, http.ErrServerClosed))
	}

	call, err := http.NewRequestWithContext(request.Context(), http.MethodPost, "https://webhook"+path, bytes.NewReader(body))
	must(err)
	call.Header.Set("Content-Type", "application/json")

	recorder := &recorded{header: http.Header{}}
	handler.ServeHTTP(recorder, call)

	answer := &admissionv1.AdmissionReview{}

	err = json.Unmarshal(recorder.body.Bytes(), answer)
	if err != nil || answer.Response == nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("webhook %s answered %q: %w", path, recorder.body.String(), err))
	}

	if !answer.Response.Allowed {
		return nil, apierrors.NewForbidden(gvr.GroupResource(), request.key.Name,
			fmt.Errorf("admission webhook %s denied the request: %s", path, answer.Response.Result.Message)) //nolint:err113 // Text.
	}

	if len(answer.Response.Patch) == 0 {
		return after, nil
	}

	return patched(request.kind, string(types.JSONPatchType), after, answer.Response.Patch)
}

type recorded struct {
	header http.Header
	body   bytes.Buffer
}

func (r *recorded) Header() http.Header               { return r.header }
func (r *recorded) WriteHeader(int)                   {}
func (r *recorded) Write(content []byte) (int, error) { return r.body.Write(content) }

func encodeObject(object map[string]any) []byte {
	data, err := json.Marshal(object)
	must(err)

	return data
}

// store commits a write. It reports whether the write has to be computed again.
func (a *simulatedAPI) store(
	request *apiRequest,
	before map[string]any,
	after map[string]any,
) (map[string]any, bool, error) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	resource := request.kind.gvr()
	wrapped := &unstructured.Unstructured{Object: after}
	key := types.NamespacedName{Namespace: wrapped.GetNamespace(), Name: wrapped.GetName()}
	current := a.objects[resource][key]

	if before == nil {
		if current != nil {
			if request.verb == verbCreate {
				return nil, false, apierrors.NewAlreadyExists(resource.GroupResource(), key.Name)
			}

			return nil, true, nil
		}

		a.uids++
		wrapped.SetUID(types.UID(fmt.Sprintf("00000000-0000-4000-8000-%012d", a.uids)))
		wrapped.SetCreationTimestamp(metav1.Now())
		wrapped.SetGeneration(1)

		return a.commit(request.actor, eventAdded, request.kind, key, nil, after), false, nil
	}

	asked := wrapped.GetResourceVersion()
	conflict := asked != "" && current != nil && asked != versionOf(current)

	switch {
	case current == nil:
		return nil, false, apierrors.NewNotFound(resource.GroupResource(), key.Name)
	case !conflict && versionOf(current) != versionOf(before):
		return nil, true, nil
	case conflict && request.verb == verbPatch && asked == versionOf(before):
		// The version came with the object the patch was computed from, not from the client.
		return nil, true, nil
	case conflict:
		return nil, false, apierrors.NewConflict(resource.GroupResource(), key.Name, errors.New("the object has been modified"))
	}

	old := &unstructured.Unstructured{Object: before}
	wrapped.SetUID(old.GetUID())
	wrapped.SetCreationTimestamp(old.GetCreationTimestamp())
	wrapped.SetDeletionTimestamp(old.GetDeletionTimestamp())
	wrapped.SetGeneration(old.GetGeneration())
	wrapped.SetResourceVersion(old.GetResourceVersion())

	if sameObject(before, after) {
		return before, false, nil
	}

	if !sameSpec(before, after) {
		wrapped.SetGeneration(old.GetGeneration() + 1)
	}

	if wrapped.GetDeletionTimestamp() != nil && len(wrapped.GetFinalizers()) == 0 {
		return a.commit(request.actor, eventDeleted, request.kind, key, before, after), false, nil
	}

	return a.commit(request.actor, eventModified, request.kind, key, before, after), false, nil
}

func versionOf(object map[string]any) string {
	return (&unstructured.Unstructured{Object: object}).GetResourceVersion()
}

func (a *simulatedAPI) commit(
	actor string,
	what string,
	kind *storedKind,
	key types.NamespacedName,
	before map[string]any,
	after map[string]any,
) map[string]any {
	a.version++
	(&unstructured.Unstructured{Object: after}).SetResourceVersion(strconv.FormatInt(a.version, 10))

	resource := kind.gvr()
	if what == eventDeleted {
		delete(a.objects[resource], key)
	} else {
		a.objects[resource][key] = after
	}

	a.history = append(a.history, change{version: a.version, at: time.Now(), what: what, resource: resource, object: after})
	close(a.changed)
	a.changed = make(chan struct{})

	if a.observe != nil {
		if what == eventDeleted {
			a.observe(actor, what, resource, before, nil)
		} else {
			a.observe(actor, what, resource, before, after)
		}
	}

	return after
}

// sameObject compares without the times of field ownership, which alone are no reason to write.
func sameObject(left map[string]any, right map[string]any) bool {
	strip := func(object map[string]any) map[string]any {
		object = runtime.DeepCopyJSON(object)
		fields, _, _ := unstructured.NestedSlice(object, metadataField, "managedFields")

		for _, field := range fields {
			delete(field.(map[string]any), "time")
		}

		if len(fields) == 0 {
			unstructured.RemoveNestedField(object, metadataField, "managedFields")
		} else {
			setNested(object, fields, metadataField, "managedFields")
		}

		return object
	}

	return reflect.DeepEqual(strip(left), strip(right))
}

func sameSpec(left map[string]any, right map[string]any) bool {
	strip := func(object map[string]any) map[string]any {
		object = maps.Clone(object)
		delete(object, metadataField)
		delete(object, statusField)

		return object
	}

	return reflect.DeepEqual(strip(left), strip(right))
}

func (a *simulatedAPI) delete(request *apiRequest, body []byte) (map[string]any, error) {
	options := &metav1.DeleteOptions{}

	if len(body) > 0 {
		err := json.Unmarshal(body, options)
		if err != nil {
			return nil, apierrors.NewBadRequest(err.Error())
		}
	}

	a.mutex.Lock()
	defer a.mutex.Unlock()

	resource := request.kind.gvr()

	before := a.objects[resource][request.key]
	if before == nil {
		return nil, apierrors.NewNotFound(resource.GroupResource(), request.key.Name)
	}

	old := &unstructured.Unstructured{Object: before}

	if options.Preconditions != nil {
		wantedUID, wantedVersion := options.Preconditions.UID, options.Preconditions.ResourceVersion
		if wantedUID != nil && *wantedUID != old.GetUID() || wantedVersion != nil && *wantedVersion != old.GetResourceVersion() {
			return nil, apierrors.NewConflict(resource.GroupResource(), request.key.Name, errors.New("precondition failed"))
		}
	}

	if len(old.GetFinalizers()) > 0 {
		if old.GetDeletionTimestamp() != nil {
			return before, nil
		}

		after := old.DeepCopy()
		now := metav1.Now()
		after.SetDeletionTimestamp(&now)
		after.SetGeneration(old.GetGeneration() + 1)

		return a.commit(request.actor, eventModified, request.kind, request.key, before, after.Object), nil
	}

	a.commit(request.actor, eventDeleted, request.kind, request.key, before, runtime.DeepCopyJSON(before))

	return map[string]any{"kind": statusKind, "apiVersion": coreVersion, statusField: metav1.StatusSuccess}, nil
}

// collectGarbage deletes the objects whose owners are all gone, as the garbage collector of kommodity does.
func (a *simulatedAPI) collectGarbage() {
	a.mutex.Lock()

	alive := map[types.UID]bool{}

	for _, objects := range a.objects {
		for _, object := range objects {
			alive[(&unstructured.Unstructured{Object: object}).GetUID()] = true
		}
	}

	type orphan struct {
		kind *storedKind
		key  types.NamespacedName
	}

	var orphans []orphan

	for resource, objects := range a.objects {
		for key, object := range objects {
			owners := (&unstructured.Unstructured{Object: object}).GetOwnerReferences()
			if len(owners) > 0 && !slices.ContainsFunc(owners, func(owner metav1.OwnerReference) bool { return alive[owner.UID] }) {
				orphans = append(orphans, orphan{kind: storedKinds()[resource], key: key})
			}
		}
	}

	a.mutex.Unlock()

	for _, found := range orphans {
		_, _ = a.delete(&apiRequest{kind: found.kind, key: found.key, actor: "garbage collector"}, nil)
	}
}

// inProcess is an http.RoundTripper that calls a handler without a network.
type inProcess struct {
	handler http.Handler
}

func (t inProcess) RoundTrip(request *http.Request) (*http.Response, error) {
	reader, writer := io.Pipe()
	response := &pipedResponse{header: http.Header{}, body: writer, started: make(chan struct{})}
	ctx, cancel := context.WithCancel(request.Context())

	received := request.WithContext(ctx)
	if received.Body == nil {
		received.Body = http.NoBody
	}

	go func() {
		defer cancel()

		t.handler.ServeHTTP(response, received)
		response.WriteHeader(http.StatusOK)

		_ = writer.Close()
	}()

	select {
	case <-response.started:
	case <-request.Context().Done():
		cancel()

		_ = reader.CloseWithError(request.Context().Err())

		return nil, request.Context().Err()
	}

	context.AfterFunc(ctx, func() {
		if request.Context().Err() != nil {
			_ = reader.CloseWithError(request.Context().Err())
		}
	})

	return &http.Response{
		StatusCode: response.code, Status: http.StatusText(response.code), Header: response.header,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, ContentLength: -1,
		Body: &pipedBody{PipeReader: reader, cancel: cancel}, Request: request,
	}, nil
}

type pipedBody struct {
	*io.PipeReader

	cancel context.CancelFunc
}

func (b *pipedBody) Close() error {
	b.cancel()

	return b.PipeReader.Close()
}

type pipedResponse struct {
	header  http.Header
	body    *io.PipeWriter
	code    int
	once    sync.Once
	started chan struct{}
}

func (r *pipedResponse) Header() http.Header { return r.header }

func (r *pipedResponse) WriteHeader(code int) {
	r.once.Do(func() {
		r.code = code
		close(r.started)
	})
}

func (r *pipedResponse) Write(content []byte) (int, error) {
	r.WriteHeader(http.StatusOK)

	return r.body.Write(content)
}

// Flush does nothing, as every write is already on its way.
func (r *pipedResponse) Flush() {}
