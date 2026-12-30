package mcpsrv

import (
	"context"
	"log/slog"
	"strings"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

func registerDestinationTool[In any, Out any](srv *mcp.Server, name, desc string, write bool,
	decode func([]byte) (In, error), run func(context.Context, api.Identity, In) (Out, error)) {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(err)
	}
	srv.AddTool(&mcp.Tool{Name: name, Description: desc, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ctx, id, denied := callerIdentity(ctx, req)
		if denied != nil {
			return denied, nil
		}
		if err := api.CheckDestinationAccess(id, write, false); err != nil {
			return toolError(ctx, err), nil
		}
		in, err := decode(req.Params.Arguments)
		if err != nil {
			return toolError(ctx, err), nil
		}
		ctx, cancel := requestScoped(ctx, req)
		defer cancel()
		out, err := run(ctx, id, in)
		if err != nil {
			return toolError(ctx, err), nil
		}
		if deleted, ok := any(out).(api.DestinationDeleted); ok {
			slog.Info("backup destination deleted", "tool", name, "org_id", id.OrgID, "user_id", id.UserID, "token_id", id.TokenID, "request_id", middleware.GetReqID(ctx), "destination_id", deleted.ID)
		}
		return jsonResult(ctx, out), nil
	})
}

func registerDestinationList(srv *mcp.Server, svc *api.Service) {
	registerDestinationTool(srv, "krill_list_backup_destinations", "List safe S3 destination metadata and schedule counts for this organization.", false,
		func(raw []byte) (struct{}, error) {
			text := strings.TrimSpace(string(raw))
			if text != "" && text != "{}" && strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, "{"), "}")) != "" {
				return struct{}{}, api.Invalid("invalid_destination_request")
			}
			if text != "" && (!strings.HasPrefix(text, "{") || !strings.HasSuffix(text, "}")) {
				return struct{}{}, api.Invalid("invalid_destination_request")
			}
			return struct{}{}, nil
		}, func(ctx context.Context, id api.Identity, _ struct{}) ([]api.DestinationView, error) {
			return svc.DestinationViews(ctx, id, 0)
		})
}

func registerDestinationGet(srv *mcp.Server, svc *api.Service) {
	registerDestinationTool(srv, "krill_get_backup_destination", "Read safe S3 destination metadata by exact ID.", false, api.DecodeDestinationID,
		func(ctx context.Context, id api.Identity, in api.DestinationIDInput) (api.DestinationView, error) {
			views, err := svc.DestinationViews(ctx, id, in.ID)
			if err != nil {
				return api.DestinationView{}, err
			}
			return views[0], nil
		})
}

func registerDestinationPreview(srv *mcp.Server, svc *api.Service) {
	registerDestinationTool(srv, "krill_preview_backup_destination", "Preview an S3 destination without a network request. Never supply credentials here; an organization owner creates it from a trusted krill-cli terminal.", true, api.DecodeDestinationTarget, svc.PreviewDestination)
}

func registerDestinationDelete(srv *mcp.Server, svc *api.Service) {
	registerDestinationTool(srv, "krill_delete_backup_destination", "Delete an unused S3 destination by its confirmed ID and current revision, without touching stored objects.", true, api.DecodeDestinationToolDelete,
		func(ctx context.Context, id api.Identity, in api.DestinationToolDelete) (api.DestinationDeleted, error) {
			return svc.DeleteDestination(ctx, id, in.ID, in.DestinationDelete)
		})
}
