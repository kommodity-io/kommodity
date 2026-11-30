package provider

import "errors"

var (
	// ErrSpecGroupMissing indicates that a CRD object is missing its spec.group field.
	ErrSpecGroupMissing = errors.New("CRD object is missing spec.group")
	// ErrFailedToConvertWebhook indicates a failure to convert a webhook from unstructured to map[string]any.
	ErrFailedToConvertWebhook = errors.New("failed to convert webhook from unstructured to map[string]any")
	// ErrWebhooksFieldMissing indicates a webhook configuration object has no webhooks field.
	ErrWebhooksFieldMissing = errors.New("webhook configuration has no webhooks field")
	// ErrWebhookPathMissing indicates a webhook entry has no clientConfig.service.path.
	ErrWebhookPathMissing = errors.New("webhook entry has no clientConfig.service.path")
)
