package metadata

import (
	"github.com/kommodity-io/kommodity/pkg/config"
	"github.com/kommodity-io/kommodity/pkg/libkapi"
	restuserdata "github.com/kommodity-io/kommodity/pkg/metadata/rest/userdata"
)

// NewServerFactory mounts the metadata endpoints on the server's HTTP mux.
func NewServerFactory(cfg *config.KommodityConfig) libkapi.ServerFactory {
	return func(serverCtx *libkapi.Ctx) error {
		serverCtx.HTTPMux().HandleFunc("GET /configs/user-data", restuserdata.GetUserData(cfg))

		return nil
	}
}
