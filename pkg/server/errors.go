package server

import "errors"

var (
	// ErrInvalidKommodityDebugVar indicates that the KOMMODITY_DEBUG environment variable not a valid bool format.
	ErrInvalidKommodityDebugVar = errors.New("KOMMODITY_DEBUG environment variable not a valid bool format")
	// ErrFailedToAppendCAData indicates that appending the CA certificate failed.
	ErrFailedToAppendCAData = errors.New("failed to append CA cert")
	// ErrMissingOIDCConfig indicates that the OIDC configuration is not set.
	ErrMissingOIDCConfig = errors.New("OIDC configuration is not set")
	// ErrTimeoutWaitingForCRD indicates that the timeout waiting for CRD to be established.
	ErrTimeoutWaitingForCRD = errors.New("timeout waiting for CRD to be established")
	// ErrStoppedWaitingForCRDs indicates that the server stopped before the CRDs the controllers need were ready.
	ErrStoppedWaitingForCRDs = errors.New("stopped before the CRDs were ready")
	// ErrTimeoutWaitingForWebhook indicates that the timeout waiting for webhook to be ready.
	ErrTimeoutWaitingForWebhook = errors.New("timeout waiting for webhook to be ready")
	// ErrNoAdminGroupConfigured indicates that no admin group is configured.
	ErrNoAdminGroupConfigured = errors.New("no admin group configured")
	// ErrWebhookServerCertsNotConfigured is returned when the webhook server certificate is not configured.
	ErrWebhookServerCertsNotConfigured = errors.New("webhook server requires a certificates to be configured")
	// ErrWebhookServerCertKeyNotConfigured is returned when the webhook server certificate and key is not configured.
	ErrWebhookServerCertKeyNotConfigured = errors.New("webhook server requires both certificate and key to be configured")
	// ErrFailedToDecodePEMBlock indicates that decoding a PEM block failed.
	ErrFailedToDecodePEMBlock = errors.New("failed to decode PEM block")
	// ErrPrivateKeyNotRSA indicates that the private key is not RSA.
	ErrPrivateKeyNotRSA = errors.New("private key is not RSA")
	// ErrFailedToParsePrivateKey indicates that failed to parse private key as PKCS1 or PKCS8.
	ErrFailedToParsePrivateKey = errors.New("failed to parse private key as PKCS1 or PKCS8")
	// ErrNotSupportedInKommodity indicates that the requested resource is not supported in Kommodity.
	ErrNotSupportedInKommodity = errors.New("not supported in Kommodity")
	// ErrDataMissingFromSecret indicates that expected data is missing from a secret.
	ErrDataMissingFromSecret = errors.New("expected data missing from secret")
)
