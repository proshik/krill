package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

type workspaceReadArgs struct {
	ProjectID int64 `json:"project_id,omitempty"`
}

type workspaceSearchArgs struct {
	workspaceReadArgs
	Query string `json:"q,omitempty"`
}

type workspaceProjectArgs struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type workspaceChangeArgs struct {
	ProjectID int64  `json:"project_id"`
	Name      string `json:"name"`
	Revision  string `json:"expected_revision"`
}

func workspaceTool[In any](name, description, action string, search bool) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, svc *api.Service) {
		schema, err := jsonschema.For[In](nil)
		if err != nil {
			panic(err)
		}
		srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			write := action != ""
			return runAgentTool(ctx, req, name, write, func(ctx context.Context, id api.Identity) (any, error) {
				if err := api.CheckWorkspaceAccess(id, write); err != nil {
					return nil, err
				}
				if write {
					return svc.ChangeWorkspace(ctx, id, action, 0, req.Params.Arguments)
				}
				project, term, err := api.DecodeWorkspaceRead(req.Params.Arguments, search)
				if err != nil {
					return nil, err
				}
				if search {
					return svc.WorkspaceSearch(ctx, id, term, project)
				}
				return svc.WorkspaceCatalog(ctx, id, project)
			}), nil
		})
	}}
}
