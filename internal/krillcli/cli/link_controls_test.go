package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/proshik/krill/internal/krillcli/cliconfig"
)

func TestLinkControlsRequireExplicitInput(t *testing.T) {
	t.Setenv(cliconfig.EnvHome, t.TempDir())
	t.Setenv(cliconfig.EnvToken, "")
	t.Setenv(cliconfig.EnvServer, "")
	t.Setenv(cliconfig.EnvContext, "")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/link" || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("unexpected Link status request")
		}
		writeJSON(w, 200, `{"role":"relay","link_host":"link.example.test","destinations":["api.example.test:443"]}`)
	}))
	defer server.Close()
	store := &cliconfig.Store{Current: "relay", Contexts: map[string]cliconfig.Context{"relay": {Server: server.URL, Token: "fixture-token"}}}
	if err := cliconfig.Save(store); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"link", "status"},
		{"--context", "relay", "link", "set-destinations"},
		{"--context", "relay", "link", "set-destinations", "--clear", "--destination", "api.example.test:443"},
		{"--context", "relay", "link", "set-destinations", "--clear"},
	} {
		root := newRoot()
		root.SetArgs(args)
		if err := root.ExecuteContext(t.Context()); err == nil || strings.Contains(err.Error(), "unknown command") {
			t.Errorf("%v: expected an explicit refusal, got %v", args, err)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("refused commands made %d API calls", n)
	}
	root := newRoot()
	root.SetArgs([]string{"--context", "relay", "link", "status"})
	if err := root.ExecuteContext(t.Context()); err != nil || calls.Load() != 1 {
		t.Fatalf("explicit status: requests %d, error %v", calls.Load(), err)
	}
}
