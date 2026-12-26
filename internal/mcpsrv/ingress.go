package mcpsrv

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const ingressPrefix = "krill_link_ingress_"

func ingressTool(verb, description string) toolRegistration {
	name := ingressPrefix + verb
	return toolRegistration{name, func(srv *mcp.Server, svc *api.Service) {
		fields := api.IngressFields(verb)
		props := make(map[string]any)
		for _, k := range fields {
			if k == "attempt" || k == "expected_peer_id" {
				props[k] = map[string]any{"type": "integer", "minimum": 1}
			} else {
				props[k] = map[string]string{"type": "string"}
			}
		}
		schema := map[string]any{"type": "object", "properties": props, "required": fields, "additionalProperties": false}
		srv.AddTool(&mcp.Tool{Name: name, Description: description + linkOperatorNote, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, verb != "operation", func(ctx context.Context, id api.Identity) (api.IngressResult, error) {
				return svc.LinkIngressCommand(ctx, id, verb, req.Params.Arguments)
			}), nil
		})
	}}
}

func NewIngressReturn(svc *api.Service, timeout time.Duration) *Server {
	return newServer(timeout, func(srv *mcp.Server) {
		for _, tool := range toolRegistrations {
			if tool.name == ingressPrefix+"operation" || tool.name == ingressPrefix+"return" {
				tool.register(srv, svc)
			}
		}
	})
}
