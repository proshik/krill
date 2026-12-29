package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/proshik/krill/internal/api"
)

const toolLinkInventory = "krill_link_inventory"

func registerLinkInventory(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, toolLinkInventory, "Read Link requirements, current local sessions, services and TLS destination policy. Peer manifests may be partial or stale. Not traffic or delivery evidence."+linkOperatorNote, false,
		func(ctx context.Context, id api.Identity, _ emptyArgs) (api.LinkInventory, error) {
			return svc.LinkInventory(ctx, id)
		})
}
