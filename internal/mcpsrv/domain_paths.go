package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const (
	toolDomainPaths    = "krill_domain_paths"
	toolSetDomainPaths = "krill_set_domain_paths"
	toolDetachDomain   = "krill_detach_domain"
)

func registerDomainPaths(srv *mcp.Server, svc *api.Service) {
	const description = "Read the exact saved application domain assignment and revision, without checking traffic. Stock only."
	srv.AddTool(&mcp.Tool{Name: toolDomainPaths, Description: description, InputSchema: map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"app", "host"},
		"properties": map[string]any{"app": map[string]string{"type": "string"}, "host": map[string]string{"type": "string"}},
	}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, toolDomainPaths, false, func(ctx context.Context, id api.Identity) (api.DomainAssignment, error) {
			return svc.AppDomainAssignment(ctx, id, "", "", req.Params.Arguments)
		}), nil
	})
}

func registerSetDomainPaths(srv *mcp.Server, svc *api.Service) {
	registerDomainAssignmentWrite(srv, svc, false)
}

func registerDetachDomain(srv *mcp.Server, svc *api.Service) {
	registerDomainAssignmentWrite(srv, svc, true)
}

func registerDomainAssignmentWrite(srv *mcp.Server, svc *api.Service, detach bool) {
	name := toolSetDomainPaths
	description := "Replace the full path set on an exact domain assignment. Stock operator only. Confirm the target and effect with the person before widening to all_paths, and supply the confirmed exact host. Read again after a conflict; do not replay."
	required := []string{"app", "host", "expected_domain_id", "expected_revision"}
	str := map[string]string{"type": "string"}
	properties := map[string]any{"app": str, "host": str, "expected_domain_id": map[string]any{"type": "integer", "minimum": 1}, "expected_revision": str, "confirm_host": str}
	if detach {
		name = toolDetachDomain
		description = "Remove the exact secondary domain assignment. Stock operator only. Show the target and consequences, obtain the person's explicit permission, then supply the confirmed exact host. Verify where traffic goes before reusing the route. Do not replay."
		required = append(required, "confirm_host")
	} else {
		required = append(required, "mode", "paths")
		properties["mode"] = map[string]any{"type": "string", "enum": []string{"prefixes", "all_paths"}}
		properties["paths"] = map[string]any{"type": "array", "items": str}
	}
	srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: map[string]any{
		"type": "object", "additionalProperties": false, "required": required, "properties": properties,
	}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, name, true, func(ctx context.Context, id api.Identity) (any, error) {
			return svc.SaveAppDomainAssignment(ctx, id, "", req.Params.Arguments, detach)
		}), nil
	})
}
