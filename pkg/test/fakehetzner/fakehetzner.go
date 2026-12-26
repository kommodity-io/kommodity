// Package fakehetzner is a stand-in for the Hetzner Cloud API that keeps its resources in memory. It covers what the
// upgrade test uses to check a project, estimate the cost and clean up.
package fakehetzner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	// Location is the only location with prices.
	Location = "fsn1"
	// AddPath takes a POST with a Resource. The real API has no such path.
	AddPath = "/fake/resources"

	serversKind  = "servers"
	networksKind = "networks"
	nameField    = "name"
	pricesField  = "prices"
)

// Resource is one resource. Kind is its path in the API, such as servers or load_balancers.
type Resource struct {
	Kind        string            `json:"kind"`
	ID          int64             `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Type        string            `json:"type,omitempty"`
	Labels      map[string]string `json:"labels"`
	// Stuck makes every delete fail.
	Stuck bool `json:"stuck,omitempty"`

	deleting bool
}

// API is the fake. Like the real one it deletes a server a moment after the call and refuses to delete a network
// while there are servers.
type API struct {
	URL string

	mutex     sync.Mutex
	nextID    int64
	resources []Resource
	deleted   []string
	reset     []string
}

// New starts a fake API that stops with the test.
func New(t *testing.T) *API {
	t.Helper()

	api := &API{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+AddPath, api.handleAdd)
	mux.HandleFunc("GET /pricing", handlePricing)
	mux.HandleFunc("GET /server_types", handleServerTypes)
	mux.HandleFunc("GET /{kind}", api.handleList)
	mux.HandleFunc("DELETE /{kind}/{id}", api.handleDelete)
	mux.HandleFunc("POST /servers/{id}/actions/reset", api.handleReset)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	api.URL = server.URL

	return api
}

// Add creates a resource.
func (a *API) Add(resource Resource) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	a.nextID++
	resource.ID = a.nextID
	a.resources = append(a.resources, resource)
}

// Names returns the kind and name of everything that exists.
func (a *API) Names() []string {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	return names(a.resources)
}

// Deleted returns the kind and name of everything that was deleted, in order.
func (a *API) Deleted() []string {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	return slices.Clone(a.deleted)
}

// Reset returns the IDs of the servers that were reset, in order.
func (a *API) Reset() []string {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	return slices.Clone(a.reset)
}

func names(resources []Resource) []string {
	result := make([]string, 0, len(resources))
	for _, resource := range resources {
		result = append(result, resource.Kind+"/"+resource.Name)
	}

	return result
}

func (a *API) handleAdd(writer http.ResponseWriter, request *http.Request) {
	var resource Resource

	err := json.NewDecoder(request.Body).Decode(&resource)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	a.Add(resource)
	writer.WriteHeader(http.StatusCreated)
}

func (a *API) handleList(writer http.ResponseWriter, request *http.Request) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	kind := request.PathValue("kind")
	selector := request.URL.Query().Get("label_selector")
	found := []Resource{}

	for _, resource := range a.resources {
		if resource.Kind == kind && matches(resource.Labels, selector) {
			found = append(found, resource)
		}
	}

	a.resources = slices.DeleteFunc(a.resources, func(resource Resource) bool {
		return resource.Kind == kind && resource.deleting
	})

	reply(writer, http.StatusOK, map[string]any{kind: found})
}

// matches supports selectors of the form key=value,key=value.
func matches(labels map[string]string, selector string) bool {
	if selector == "" {
		return true
	}

	for term := range strings.SplitSeq(selector, ",") {
		key, value, _ := strings.Cut(term, "=")
		if labels[key] != value {
			return false
		}
	}

	return true
}

func (a *API) handleDelete(writer http.ResponseWriter, request *http.Request) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	kind := request.PathValue("kind")

	index := slices.IndexFunc(a.resources, func(resource Resource) bool {
		return resource.Kind == kind && strconv.FormatInt(resource.ID, 10) == request.PathValue("id")
	})
	if index < 0 {
		replyError(writer, http.StatusNotFound, "not_found")

		return
	}

	inUse := kind == networksKind && slices.ContainsFunc(a.resources, func(resource Resource) bool {
		return resource.Kind == serversKind
	})
	if inUse || a.resources[index].Stuck {
		replyError(writer, http.StatusConflict, "resource_in_use")

		return
	}

	if !a.resources[index].deleting {
		a.deleted = append(a.deleted, names(a.resources[index:index+1])...)
	}

	if kind == serversKind {
		a.resources[index].deleting = true

		reply(writer, http.StatusOK, map[string]any{"action": map[string]any{"id": 1, "status": "running"}})

		return
	}

	a.resources = slices.Delete(a.resources, index, index+1)

	writer.WriteHeader(http.StatusNoContent)
}

func (a *API) handleReset(writer http.ResponseWriter, request *http.Request) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	a.reset = append(a.reset, request.PathValue("id"))

	reply(writer, http.StatusCreated, map[string]any{"action": map[string]any{"id": 1, "status": "success"}})
}

func handlePricing(writer http.ResponseWriter, _ *http.Request) {
	prices := func(hourly string) []map[string]any {
		return []map[string]any{{"location": Location, "price_hourly": price(hourly)}}
	}

	reply(writer, http.StatusOK, map[string]any{"pricing": map[string]any{
		"currency":            "EUR",
		"image":               map[string]any{"price_per_gb_month": price("0.0100")},
		"load_balancer_types": []map[string]any{{"id": 1, nameField: "lb11", pricesField: prices("0.0100")}},
		// hcloud-go sizes the list of primary IP prices by this one.
		"floating_ips": []map[string]any{{"type": "ipv4"}},
		"primary_ips":  []map[string]any{{"type": "ipv4", pricesField: prices("0.0010")}},
	}})
}

func price(net string) map[string]string {
	return map[string]string{"net": net}
}

// handleServerTypes knows every type, except that sold-out cannot be ordered.
func handleServerTypes(writer http.ResponseWriter, request *http.Request) {
	name := request.URL.Query().Get(nameField)

	reply(writer, http.StatusOK, map[string]any{"server_types": []map[string]any{{
		"id": 1, nameField: name,
		"locations": []map[string]any{{"id": 1, nameField: Location, "available": name != "sold-out"}},
		pricesField: []map[string]any{{"location": Location, "price_hourly": price("0.0200")}},
	}}})
}

func replyError(writer http.ResponseWriter, status int, code string) {
	reply(writer, status, map[string]any{"error": map[string]string{"code": code, "message": code}})
}

func reply(writer http.ResponseWriter, status int, body any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)

	_ = json.NewEncoder(writer).Encode(body) //nolint:errchkjson // a test server
}
