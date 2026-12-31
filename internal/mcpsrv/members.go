package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

type memberListArgs struct {
	After int64 `json:"after,omitempty"`
}
type memberConfirm struct {
	Confirm bool `json:"confirm"`
}
type memberAddArgs struct {
	memberConfirm
	RequestID string `json:"request_id"`
	Role      string `json:"role"`
}
type memberTargetArgs struct {
	memberConfirm
	MemberID int64  `json:"member_id"`
	Revision string `json:"expected_revision"`
}
type memberRoleArgs struct {
	memberTargetArgs
	Role string `json:"role"`
}

func memberTool[In any](name, desc, action string) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, svc *api.Service) {
		schema, err := jsonschema.For[In](nil)
		if err != nil {
			panic(err)
		}
		srv.AddTool(&mcp.Tool{Name: name, Description: desc, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			write := action != ""
			return runAgentTool(ctx, req, name, write, func(ctx context.Context, id api.Identity) (any, error) {
				if err := svc.CheckMemberAccess(ctx, id, write); err != nil {
					return nil, err
				}
				if write {
					return svc.ChangeOrganizationMembers(ctx, id, action, 0, req.Params.Arguments)
				}
				after, err := api.DecodeMemberList(req.Params.Arguments)
				if err != nil {
					return nil, err
				}
				return svc.ListOrganizationMembers(ctx, id, after)
			}), nil
		})
	}}
}
