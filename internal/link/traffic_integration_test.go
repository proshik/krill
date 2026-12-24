//go:build integration

package link_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/server"
)

type bearerTransport string

func (token bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(token))
	return http.DefaultTransport.RoundTrip(r)
}

func TestPairedLinkTrafficThroughAgentSurfaces(t *testing.T) {
	ctx := t.Context()
	binary := filepath.Join(t.TempDir(), "krill-cli")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", binary, "../../cmd/krill-cli").CombinedOutput(); err != nil {
		t.Fatalf("build krill-cli: %v\n%s", err, out)
	}
	t.Setenv("KRILL_CLI_HOME", t.TempDir())
	t.Setenv("KRILL_CLI_CONTEXT", "")
	relay, pool, request, restart := link.PairedTrafficFixture(t)
	q := db.New(pool)
	authSvc, orgSvc := auth.NewService(q), org.NewService(q)
	const email = "traffic@example.test"
	if err := authSvc.SeedAdmin(ctx, email, "disposable-traffic-fixture"); err != nil {
		t.Fatal(err)
	}
	user, err := q.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	organization, err := q.GetOrganizationBySlug(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	issue := func(level string) string {
		t.Helper()
		plain, prefix, hash, err := api.GenerateToken()
		if err != nil {
			t.Fatal("could not generate test token")
		}
		if _, err := q.CreateAPIToken(ctx, db.CreateAPITokenParams{UserID: user.ID, OrgID: organization.ID,
			Name: level, TokenHash: hash, Prefix: prefix, Level: level}); err != nil {
			t.Fatal("could not store test token")
		}
		return plain
	}
	token := issue("operator")
	startHTTP := func(l *link.Service) *httptest.Server {
		s := server.New(config.Config{AgentAPIEnabled: true}, authSvc, orgSvc, q, nil, nil, nil, nil)
		s.SetLink(l)
		s.SetAPI(api.NewAuthenticator(q, orgSvc), api.NewService(q, nil, nil))
		h := httptest.NewServer(s.Router())
		t.Cleanup(h.Close)
		return h
	}
	h := startHTTP(relay)
	httpClient := &http.Client{Transport: bearerTransport(token), Timeout: 5 * time.Second}
	snapshot := func(h *httptest.Server, query string) api.LinkTrafficSnapshot {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.URL+"/api/v1/link/traffic?peer=msk"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out api.LinkTrafficSnapshot
		if resp.StatusCode != 200 {
			t.Fatalf("REST snapshot: HTTP %d", resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	decode := func(raw []byte) api.LinkTrafficSnapshot {
		t.Helper()
		var out api.LinkTrafficSnapshot
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode snapshot: %v", err)
		}
		return out
	}
	invoke := func(credential string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, "link", "traffic", "msk", "--service-id", "9007199254740993", "--destination", "api.example.com:443")
		cmd.Dir = filepath.Dir(binary)
		cmd.Env = append(cmd.Environ(), "KRILL_SERVER="+h.URL, "KRILL_TOKEN="+credential)
		return cmd.Output()
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "traffic-check", Version: "1"}, nil)
	session, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: h.URL + "/mcp", HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	const target, neighbor int64 = 9007199254740993, 9007199254740994
	request(target)
	request(neighbor)
	before := snapshot(h, "")
	request(target)
	after := snapshot(h, "")
	if len(before.Series) != 2 || len(after.Series) != 2 || before.Series[0].ServiceID != target || before.Series[1].ServiceID != neighbor ||
		before.CounterSetID == "" || before.CounterSetID != after.CounterSetID || before.PeerID <= 0 || before.PeerID != after.PeerID ||
		!after.SampledAt.After(before.SampledAt) || before.Series[1] != after.Series[1] ||
		after.Series[0].BytesToDestination <= before.Series[0].BytesToDestination ||
		after.Series[0].BytesFromDestination <= before.Series[0].BytesFromDestination {
		t.Fatalf("wrong traffic delta: before %+v; after %+v", before, after)
	}
	t.Logf("target service increased by %d bytes to and %d from the HTTPS destination; neighboring service unchanged",
		after.Series[0].BytesToDestination-before.Series[0].BytesToDestination, after.Series[0].BytesFromDestination-before.Series[0].BytesFromDestination)

	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "krill_link_traffic", Arguments: json.RawMessage(`{"peer":"msk","service_id":9007199254740993,"destination":"api.example.com:443"}`)})
	if err != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("MCP traffic tool failed: %v, %+v", err, result)
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatal("MCP traffic tool did not return JSON text")
	}
	cliOut, err := invoke(token)
	if err != nil {
		t.Fatalf("krill-cli traffic: %v", err)
	}
	for _, sample := range []api.LinkTrafficSnapshot{decode([]byte(text.Text)), decode(cliOut)} {
		if sample.CounterSetID != after.CounterSetID || sample.PeerID != after.PeerID || sample.SampledAt.Before(after.SampledAt) ||
			!reflect.DeepEqual(sample.Series, after.Series[:1]) || sample.GlobalOverflow != nil || sample.PeerOverflow != nil {
			t.Fatalf("filtered MCP/CLI sample does not match REST: %+v", sample)
		}
	}
	if out, err := invoke(issue("provision")); err == nil || len(out) != 0 {
		t.Fatalf("non-operator CLI returned a snapshot or succeeded: %v", err)
	} else if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 6 {
		t.Fatalf("non-operator CLI did not exit with auth failure: %v", err)
	}

	for serviceID := int64(9); serviceID <= 263; serviceID++ {
		request(serviceID)
	}
	full := snapshot(h, "")
	miss := snapshot(h, "&service_id=263")
	if len(full.Series) != 256 || len(miss.Series) != 0 || miss.PeerOverflow == nil || miss.PeerOverflow.Connections != 1 ||
		miss.PeerOverflow.BytesToDestination == 0 || miss.PeerOverflow.BytesFromDestination == 0 || miss.GlobalOverflow != nil {
		t.Fatalf("per-peer overflow was lost or attributed to service 263: rows=%d, filtered=%+v", len(full.Series), miss)
	}
	t.Log("256 detailed series; service 263 has no detail and the separate peer overflow contains both directions")

	reset := snapshot(startHTTP(restart()), "")
	if reset.PeerID != after.PeerID || reset.CounterSetID == "" || reset.CounterSetID == after.CounterSetID || len(reset.Series) != 0 || reset.PeerOverflow != nil {
		t.Fatalf("new relay counter set is not distinguishable: %+v", reset)
	}
	t.Log("relay restart preserved the peer, replaced the counter-set ID, and returned no stale detail")
}
