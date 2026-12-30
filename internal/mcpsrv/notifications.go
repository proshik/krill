package mcpsrv

import (
	"bytes"
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

func notificationTools() []toolRegistration {
	return []toolRegistration{
		{"krill_notifications", func(s *mcp.Server, v *api.Service) {
			addNotificationTool[struct{}](s, "krill_notifications", "Read the organization's ordinary Telegram policy (org admin or owner).", false,
				func(ctx context.Context, a api.NotificationActor, _ []byte) (api.NotificationSettings, error) {
					return v.Notifications().Settings(ctx, a)
				})
		}},
		{"krill_notification_preview", func(s *mcp.Server, v *api.Service) {
			addNotificationTool[struct{}](s, "krill_notification_preview", "Check ordinary digest readiness without sending. No destination, content or infrastructure data.", false,
				func(ctx context.Context, a api.NotificationActor, _ []byte) (api.NotificationPreview, error) {
					return v.Notifications().Preview(ctx, a)
				})
		}},
		{"krill_set_notifications", func(s *mcp.Server, v *api.Service) {
			addNotificationTool[api.NotificationSave](s, "krill_set_notifications", "Save the ordinary Telegram policy at its current revision (live operator only). No credentials, destination, infrastructure or delivery.", true,
				func(ctx context.Context, a api.NotificationActor, raw []byte) (api.NotificationSettings, error) {
					in, err := api.DecodeNotificationSave(raw)
					if err != nil {
						return api.NotificationSettings{}, err
					}
					return v.Notifications().Save(ctx, a, in)
				})
		}},
	}
}

func addNotificationTool[In, Out any](s *mcp.Server, name, description string, write bool, call func(context.Context, api.NotificationActor, []byte) (Out, error)) {
	input, err := jsonschema.For[In](nil)
	if err != nil {
		panic(err)
	}
	output, err := jsonschema.For[Out](nil)
	if err != nil {
		panic(err)
	}
	s.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: input, OutputSchema: output}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, name, write, func(ctx context.Context, id api.Identity) (Out, error) {
			var zero Out
			actor := api.NotificationPAT(id)
			if err := actor.Authorize(write, false); err != nil {
				return zero, err
			}
			raw := bytes.TrimSpace(req.Params.Arguments)
			if !write && len(raw) != 0 && !bytes.Equal(raw, []byte("{}")) {
				return zero, api.Invalid("invalid_notification_request")
			}
			return call(ctx, actor, raw)
		}), nil
	})
}
