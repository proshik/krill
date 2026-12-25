package mcpsrv_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
)

func TestReleaseToolsRejectActiveIngress(t *testing.T) {
	f := newSmokeFixture(t)
	f.svc.SetIngressDeploy(func(context.Context, db.Application, string) (int64, error) {
		return 0, fmt.Errorf("unexpected special deploy call")
	})
	url, sid := startSession(t, f.authn, f.svc, f.token)
	for _, tc := range []struct {
		name string
		args string
	}{
		{"krill_apply_settings", `{"app":"1","expected_latest_deployment_id":0}`},
		{"krill_rollback", `{"app":"1","expected_latest_deployment_id":0,"source_deployment_id":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tc.name, tc.args)
			res := callTool(t, url, f.token, sid, body)
			if !res.IsError || len(res.Content) != 1 || !strings.HasPrefix(res.Content[0].Text, "ingress_locked:") {
				t.Fatalf("expected typed ingress refusal, got %+v", res)
			}
		})
	}
}
