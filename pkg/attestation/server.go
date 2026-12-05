package attestation

import (
	restutils "github.com/kommodity-io/kommodity/pkg/attestation/rest"
	restnonce "github.com/kommodity-io/kommodity/pkg/attestation/rest/nonce"
	restreport "github.com/kommodity-io/kommodity/pkg/attestation/rest/report"
	resttrust "github.com/kommodity-io/kommodity/pkg/attestation/rest/trust"
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/libkapi"
	"github.com/kommodity-io/kommodity/pkg/net"
)

const (
	// AttestationNonceEndpoint is the endpoint for obtaining a nonce.
	AttestationNonceEndpoint = "/nonce"

	// AttestationReportEndpoint is the endpoint for submitting an attestation report.
	AttestationReportEndpoint = "/report"

	// AttestationTrustEndpoint is the endpoint for checking trust status based on an attestation report.
	AttestationTrustEndpoint = "/report/{ip}/trust"
)

// NewServerFactory mounts the attestation endpoints on the server's HTTP mux.
func NewServerFactory(cfg *config.KommodityConfig) libkapi.ServerFactory {
	return func(serverCtx *libkapi.Ctx) error {
		mux := serverCtx.HTTPMux()
		rateLimiter := net.NewRateLimiter()
		nonceStore := restutils.NewNonceStore(cfg.AttestationConfig.NonceTTL)

		mux.HandleFunc("GET "+AttestationNonceEndpoint, restnonce.GetNonce(nonceStore, rateLimiter))
		mux.HandleFunc("POST "+AttestationReportEndpoint, restreport.PostReport(nonceStore, cfg))
		mux.HandleFunc("GET "+AttestationTrustEndpoint, resttrust.GetTrust(cfg))

		return nil
	}
}
