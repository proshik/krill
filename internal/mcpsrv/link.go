package mcpsrv

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/proshik/krill/internal/api"
)

// addLinkTool keeps request identity, cancellation and error mapping identical
// across Link calls. Non-nil Go errors bypass the adapter's safe error mapping.
func addLinkTool[In, Out any](srv *mcp.Server, name, description string, mutates bool, call func(context.Context, api.Identity, In) (Out, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			return runAgentTool(ctx, req, name, mutates, func(ctx context.Context, id api.Identity) (Out, error) {
				return call(ctx, id, in)
			}), nil, nil
		})
}

func runAgentTool[Out any](ctx context.Context, req *mcp.CallToolRequest, name string, mutates bool, call func(context.Context, api.Identity) (Out, error)) *mcp.CallToolResult {
	ctx, id, failed := callerIdentity(ctx, req)
	if failed != nil {
		return failed
	}
	ctx, cancel := requestScoped(ctx, req)
	defer cancel()
	out, err := call(ctx, id)
	if err != nil {
		return toolError(ctx, err)
	}
	if mutates {
		slog.InfoContext(ctx, "agent API mutation accepted", "tool", name, "token_id", id.TokenID,
			"user_id", id.UserID, "org_id", id.OrgID, "request_id", middleware.GetReqID(ctx))
	}
	return jsonResult(ctx, out)
}

// The SDK's typed wrapper validates through map[string]any and re-encodes
// inputs (rounding int64 values); it also returns validator detail verbatim.
// Keep the SDK's flat schema inference but decode the original arguments
// directly for exact IDs and credential input. Arguments is one JSON value
// already framed and verified by the JSON-RPC decoder.
func addRawLinkMutation[In any](srv *mcp.Server, name, description string, valid func(In) bool, call func(context.Context, api.Identity, In) error) {
	inputSchema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(err)
	}
	outputSchema, err := jsonschema.For[map[string]string](nil)
	if err != nil {
		panic(err)
	}
	srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: inputSchema, OutputSchema: outputSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, true, func(ctx context.Context, id api.Identity) (map[string]string, error) {
				d := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
				d.DisallowUnknownFields()
				var in *In
				if err := d.Decode(&in); err != nil || in == nil || !valid(*in) {
					return nil, api.Invalid("expected valid Link arguments")
				}
				return okResult, call(ctx, id, *in)
			}), nil
		})
}

const linkOperatorNote = " Requires an operator token with live organization and instance admin rights. Operates on the entire instance."

const toolLinkIngressStatus = "krill_link_ingress_status"

func registerLinkIngressStatus(srv *mcp.Server, svc *api.Service) {
	schema, err := jsonschema.For[struct{}](nil)
	if err != nil {
		panic(err)
	}
	srv.AddTool(&mcp.Tool{
		Name: toolLinkIngressStatus, InputSchema: schema,
		Description: "Read local Link ingress state: relay reservations or client gateway ownership, proof freshness and admission. Not a public DNS/TLS check." + linkOperatorNote,
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, toolLinkIngressStatus, false, func(ctx context.Context, id api.Identity) (api.LinkIngressReport, error) {
			args := bytes.TrimSpace(req.Params.Arguments)
			if len(args) != 0 && !(len(args) >= 2 && args[0] == '{' && args[len(args)-1] == '}' && len(bytes.TrimSpace(args[1:len(args)-1])) == 0) {
				return api.LinkIngressReport{}, api.Invalid("expected empty Link ingress arguments")
			}
			return svc.LinkIngressStatus(ctx, id)
		}), nil
	})
}

func registerLinkStatus(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, "krill_link_status", "Read Link role, pairing and egress status without secrets."+linkOperatorNote, false,
		func(ctx context.Context, id api.Identity, _ emptyArgs) (api.LinkStatus, error) {
			return svc.LinkStatus(ctx, id)
		})
}

func registerLinkTraffic(srv *mcp.Server, svc *api.Service) {
	const name = "krill_link_traffic"
	schema, err := jsonschema.For[api.LinkTrafficInput](nil)
	if err != nil {
		panic(err)
	}
	srv.AddTool(&mcp.Tool{
		Name: name, InputSchema: schema,
		Description: "Read cumulative relay egress bytes to and from TLS destinations for one paired peer. Service IDs are local to the peer. Compare matching series only with the same peer_id and counter_set_id. Empty series means no tracked detail, not zero traffic. Overflow is unfiltered and not attributable to a service or destination." + linkOperatorNote,
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, name, false, func(ctx context.Context, id api.Identity) (api.LinkTrafficSnapshot, error) {
			in, ok := decodeLinkTrafficArgs(req.Params.Arguments)
			if !ok {
				return api.LinkTrafficSnapshot{}, api.Invalid("expected valid Link traffic arguments")
			}
			return svc.LinkTraffic(ctx, id, in)
		}), nil
	})
}

// Read the original JSON: the typed MCP wrapper rounds large integers and collapses duplicate keys.
func decodeLinkTrafficArgs(raw json.RawMessage) (api.LinkTrafficInput, bool) {
	var in api.LinkTrafficInput
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return in, false
	}
	seen := make(map[string]bool, 3)
	for d.More() {
		tok, err := d.Token()
		key, ok := tok.(string)
		if err != nil || !ok || seen[key] {
			return in, false
		}
		seen[key] = true
		var value any
		switch key {
		case "peer":
			value = &in.Peer
		case "service_id":
			value = &in.ServiceID
		case "destination":
			value = &in.Destination
		default:
			return in, false
		}
		if err := d.Decode(value); err != nil {
			return in, false
		}
	}
	end, err := d.Token()
	return in, err == nil && end == json.Delim('}')
}

func registerLinkSetRole(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, "krill_link_set_role", "Set the desired Link role and, for a relay, its public Link hostname."+linkOperatorNote, true,
		func(ctx context.Context, id api.Identity, in api.LinkRoleInput) (map[string]string, error) {
			return okResult, svc.SetLinkRole(ctx, id, in)
		})
}

func registerAppLink(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, "krill_app_link", "Read saved and offered Link egress destinations for an app in a granted organization.", false,
		func(ctx context.Context, id api.Identity, in appRefArgs) (api.AppLinkStatus, error) {
			return svc.AppLink(ctx, id, in.App)
		})
}

type appEgressArgs struct {
	App string `json:"app"`
	api.EgressInput
}

func registerAppSetEgress(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, "krill_app_set_egress", "Save the complete Link egress selection for an app in a granted organization. Requires write permission. Confirm production saves before calling: connected apps can change routing before a deploy. Pending compares saved destinations with the last successful deploy that recorded Link.", true,
		func(ctx context.Context, id api.Identity, in appEgressArgs) (api.EgressResult, error) {
			return svc.SetAppEgress(ctx, id, in.App, in.EgressInput)
		})
}

func registerLinkRemovePeer(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, "krill_link_remove_peer", "Remove a relay peer by name and drop its session; a missing peer is already removed."+linkOperatorNote, true,
		func(ctx context.Context, id api.Identity, in api.LinkPeerInput) (map[string]string, error) {
			return okResult, svc.RemoveLinkPeer(ctx, id, in)
		})
}

func registerLinkUnpair(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, "krill_link_unpair", "Forget the client's pairing credentials without removing the peer from the relay."+linkOperatorNote, true,
		func(ctx context.Context, id api.Identity, _ emptyArgs) (map[string]string, error) {
			return okResult, svc.UnpairLink(ctx, id)
		})
}

func registerLinkPairingCode(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, "krill_link_pairing_code", "Issue a new one-time secret for a relay peer. Never log the code. This call is not idempotent; do not retry it automatically."+linkOperatorNote, true, svc.IssueLinkPairingCode)
}

type linkPairArgs struct {
	Code *string `json:"code" jsonschema:"one-time pairing code from the relay; never log it"`
}

func registerLinkPair(srv *mcp.Server, svc *api.Service) {
	addRawLinkMutation(srv, "krill_link_pair", "Redeem a one-time relay code on an unpaired client. An already_paired error leaves the existing pairing intact and does not redeem any code."+linkOperatorNote,
		func(in linkPairArgs) bool { return in.Code != nil },
		func(ctx context.Context, id api.Identity, in linkPairArgs) error {
			return svc.PairLink(ctx, id, api.LinkPairInput{Code: *in.Code})
		})
}

func registerLinkSetDestinations(srv *mcp.Server, svc *api.Service) {
	addLinkTool(srv, "krill_link_set_destinations", "Replace the relay's complete TLS host:port allowlist. Omitted destinations lose access; pass [] to clear."+linkOperatorNote, true,
		func(ctx context.Context, id api.Identity, in api.EgressInput) (map[string]string, error) {
			return okResult, svc.SetLinkDestinations(ctx, id, in)
		})
}

func registerLinkSetOrgGrants(srv *mcp.Server, svc *api.Service) {
	addRawLinkMutation(srv, "krill_link_set_org_grants", "Replace the client's complete set of granted organization IDs. Omitted organizations lose access; pass [] to clear."+linkOperatorNote,
		func(in api.LinkOrgGrantsInput) bool { return in.Orgs != nil }, svc.SetLinkOrgGrants)
}
