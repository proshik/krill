package templates

import (
	"bytes"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
)

func TestNotificationManualFormsRequireProtectedConfiguredChannel(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		view                         NotifyView
		test, digest, infrastructure bool
	}{
		{name: "unconfigured HTTPS", view: NotifyView{Protected: true}},
		{name: "configured HTTP", view: NotifyView{Settings: api.NotificationSettings{Configured: true, NotificationPolicy: api.NotificationPolicy{Enabled: true}}}},
		{name: "disabled channel", view: NotifyView{Protected: true, Settings: api.NotificationSettings{Configured: true}}, test: true},
		{name: "ordinary admin", view: NotifyView{Protected: true, Settings: api.NotificationSettings{Configured: true, Revision: 1, NotificationPolicy: api.NotificationPolicy{Enabled: true}}, Infrastructure: api.NotificationInfrastructure{Enabled: true, Revision: 1}}, test: true, digest: true},
		{name: "operator", view: NotifyView{Protected: true, CanInfra: true, Settings: api.NotificationSettings{Configured: true, Revision: 1, NotificationPolicy: api.NotificationPolicy{Enabled: true}}, Infrastructure: api.NotificationInfrastructure{Enabled: true, Revision: 1}}, test: true, digest: true, infrastructure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := Notifications(db.Organization{ID: 1}, "owner", tc.view).Render(t.Context(), &buf); err != nil {
				t.Fatal(err)
			}
			html := buf.String()
			for path, want := range map[string]bool{"/prepare/test": tc.test, "/prepare/digest": tc.digest, "/prepare/infrastructure-digest": tc.infrastructure} {
				if got := strings.Contains(html, `action="/orgs/1/notifications`+path+`"`); got != want {
					t.Errorf("form %s present = %v, want %v", path, got, want)
				}
			}
			for _, path := range []string{"/test", "/digest", "/confirm/test", "/confirm/digest", "/confirm/infrastructure-digest"} {
				if strings.Contains(html, `action="/orgs/1/notifications`+path+`"`) {
					t.Fatalf("settings page offers direct delivery at %s", path)
				}
			}
		})
	}
}
