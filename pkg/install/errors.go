package install

// Error message templates: each failure wraps the underlying error with the
// failing resource name as context.
const (
	errDecodeManifest = "failed to decode the %s manifest: %w"
	errConvertBinding = "failed to convert the %s binding: %w"
	errCreateObject   = "failed to create %s: %w"
	errGetObject      = "failed to get existing %s: %w"
	errUpdateObject   = "failed to update %s: %w"
)
