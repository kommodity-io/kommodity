package libkapi_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"

	"github.com/kommodity-io/kommodity/pkg/libkapi"
)

const (
	auditedConfigMapName = "audited-configmap"
	auditedSecretName    = "audited-secret"
	auditPollInterval    = 50 * time.Millisecond
	auditPollTimeout     = 10 * time.Second

	// testAuditPolicy logs Secrets with their full request/response bodies,
	// ConfigMaps with metadata only, and nothing else.
	testAuditPolicy = `apiVersion: audit.k8s.io/v1
kind: Policy
omitStages: ["RequestReceived"]
rules:
- level: RequestResponse
  resources:
  - group: ""
    resources: ["secrets"]
- level: Metadata
  resources:
  - group: ""
    resources: ["configmaps"]
- level: None
`
)

// TestServerWithAudit checks that WithAudit writes an audit.k8s.io/v1 Event
// per request at the level the policy selects for it.
func TestServerWithAudit(t *testing.T) {
	t.Parallel()

	auditLog := &syncBuffer{}

	kubeClient := newKubeClient(t, startTestServer(t, "audit.db",
		libkapi.WithAudit(libkapi.AuditConfig{Policy: []byte(testAuditPolicy), Writer: auditLog})))

	ctx := context.Background()

	_, err := kubeClient.CoreV1().ConfigMaps(metav1.NamespaceDefault).Create(ctx,
		&corev1.ConfigMap{Name: auditedConfigMapName}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = kubeClient.CoreV1().Secrets(metav1.NamespaceDefault).Create(ctx,
		&corev1.Secret{Name: auditedSecretName}, metav1.CreateOptions{})
	require.NoError(t, err)

	configMapEvent := requireEventuallyAudited(t, auditLog, "configmaps", auditedConfigMapName)
	assert.Equal(t, auditv1.LevelMetadata, configMapEvent.Level)
	assert.Nil(t, configMapEvent.RequestObject, "Metadata level must not log the request body")

	secretEvent := requireEventuallyAudited(t, auditLog, "secrets", auditedSecretName)
	assert.Equal(t, auditv1.LevelRequestResponse, secretEvent.Level)
	assert.NotNil(t, secretEvent.RequestObject, "RequestResponse level must log the request body")
}

func TestWithAuditRejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	_, err := libkapi.New(context.Background(),
		libkapi.WithAudit(libkapi.AuditConfig{Policy: []byte(testAuditPolicy)}))
	require.ErrorIs(t, err, libkapi.ErrAuditWriterRequired)

	_, err = libkapi.New(context.Background(),
		libkapi.WithAudit(libkapi.AuditConfig{Policy: []byte("kind: NotAPolicy"), Writer: &syncBuffer{}}))
	require.ErrorIs(t, err, libkapi.ErrInvalidAuditPolicy)
}

// requireEventuallyAudited polls auditLog for the ResponseComplete event of a
// successful create of the named resource, and returns it. Polling covers
// the audit filter writing its event just after the response is sent.
func requireEventuallyAudited(t *testing.T, auditLog *syncBuffer, resource string, name string) auditv1.Event {
	t.Helper()

	var found *auditv1.Event

	require.Eventually(t, func() bool {
		found = findCreateEvent(auditLog.String(), resource, name)

		return found != nil
	}, auditPollTimeout, auditPollInterval, "no audit event for creating %s %q", resource, name)

	return *found
}

func findCreateEvent(auditLog string, resource string, name string) *auditv1.Event {
	scanner := bufio.NewScanner(strings.NewReader(auditLog))

	for scanner.Scan() {
		event := auditv1.Event{}

		err := json.Unmarshal(scanner.Bytes(), &event)
		if err != nil || event.ObjectRef == nil || event.ResponseStatus == nil {
			continue
		}

		if event.Verb == "create" && event.Stage == auditv1.StageResponseComplete &&
			event.ObjectRef.Resource == resource && event.ObjectRef.Name == name &&
			event.ResponseStatus.Code == http.StatusCreated {
			return &event
		}
	}

	return nil
}

// syncBuffer is a bytes.Buffer safe for the concurrent writes the audit
// backend makes from many requests at once.
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.Write(p) //nolint:wrapcheck // passthrough io.Writer
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buffer.String()
}
