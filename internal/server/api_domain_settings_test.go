package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
)

func getSettings(t *testing.T, h http.Handler, token, ref, host string) api.DomainSettingsResult {
	t.Helper()
	rec := apiDo(t, h, "GET", "/api/v1/apps/"+ref+"/domain-settings?host="+host, token)
	var got api.DomainSettingsResult
	decodeInto(t, rec, &got)
	if got.Revision == "" || got.Saved.Host != host || got.Route != "unverified" || got.LabelSync != "not_requested" || strings.Contains(rec.Body.String(), "private-marker") || strings.Contains(rec.Body.String(), "192.0.2.") {
		t.Fatalf("unexpected settings: %s", rec.Body)
	}
	return got
}

func domainBody(d api.DomainSettingsResult, setting string, value bool) string {
	return fmt.Sprintf(`{"host":%q,"expected_revision":%q,"setting":%q,"value":%t}`, d.Saved.Host, d.Revision, setting, value)
}

func putSettings(h http.Handler, token, ref, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("PUT", "/api/v1/apps/"+ref+"/domain-settings", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDomainSettingsStalledBody(t *testing.T) {
	f := seedProvision(t)
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	for _, tc := range []struct {
		name, token string
		want        int
	}{
		{"read token before body", f.readTok, http.StatusForbidden},
		{"write token stalled body", f.writeTok, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", ts.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "PUT /api/v1/apps/proj/prod/web/domain-settings HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nContent-Length: 128\r\nExpect: 100-continue\r\n\r\n", tc.token); err != nil {
				t.Fatal(err)
			}
			r := bufio.NewReader(conn)
			resp, err := http.ReadResponse(r, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == http.StatusBadRequest && resp.StatusCode == http.StatusContinue {
				resp.Body.Close()
				resp, err = http.ReadResponse(r, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("got %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestDomainSettingsConditionalWrite(t *testing.T) {
	f := seedProvision(t)
	ctx := t.Context()
	const ref = "proj/prod/web"
	d, err := f.q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: "alias.example.test", Paths: "/hook\n/v2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetDomainBasicAuth(ctx, db.SetDomainBasicAuthParams{ID: d.ID, BasicAuthUsers: "private-marker:hash"}); err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetDomainAllowedIPs(ctx, db.SetDomainAllowedIPsParams{ID: d.ID, AllowedIps: "192.0.2.1/32"}); err != nil {
		t.Fatal(err)
	}
	current := getSettings(t, f.h, f.readTok, ref, d.Host)
	if current.PrimaryHost != "prov-web.example.test" || current.HostApps != 1 || len(current.Saved.Protection) != 2 {
		t.Fatal(current)
	}
	body := domainBody(current, "exposed", true)
	foreign := seedTwoOrgs(t, f.q, org.NewService(f.q)).foreignToken
	for _, tc := range []struct {
		token, body string
		status      int
	}{
		{f.readTok, body, 403},
		{foreign, body, 404},
		{f.writeTok, strings.Replace(body, d.Host, "absent.test", 1), 404},
		{f.writeTok, `{"host":"alias.example.test","setting":"exposed","value":true}`, 400},
		{f.writeTok, strings.Replace(body, "true", "null", 1), 400}, {f.writeTok, body + "{}", 400},
		{f.writeTok, strings.Replace(body, `"value":true`, `"value":false,"value":true`, 1), 400},
		{f.writeTok, strings.Replace(body, `"value":true`, `"value":true,"paths":[]`, 1), 400},
		{f.writeTok, domainBody(current, "primary", false), 400}, {f.writeTok, domainBody(current, "via_relay", true), 400},
	} {
		if rec := putSettings(f.h, tc.token, itoaTest(f.appID), tc.body); rec.Code != tc.status {
			t.Fatalf("%s: got %d, want %d: %s", tc.body, rec.Code, tc.status, rec.Body)
		}
	}
	var out api.DomainSettingsResult
	decodeInto(t, putSettings(f.h, f.writeTok, ref, body), &out)
	if !out.Changed || !out.Saved.Exposed || out.Route != "unverified" || out.Revision == current.Revision {
		t.Fatal(out)
	}
	if rec := putSettings(f.h, f.writeTok, ref, body); rec.Code != 409 {
		t.Fatalf("stale retry: %d", rec.Code)
	}
	var repeat api.DomainSettingsResult
	decodeInto(t, putSettings(f.h, f.writeTok, ref, domainBody(out, "exposed", true)), &repeat)
	if repeat.Changed || repeat.Revision != out.Revision || repeat.LabelSync != "requested" {
		t.Fatal(repeat)
	}
	stored, err := f.q.GetDomain(ctx, d.ID)
	if err != nil || !stored.Exposed || stored.Paths != d.Paths || stored.BasicAuthUsers != "private-marker:hash" || stored.AllowedIps != "192.0.2.1/32" {
		t.Fatal("exposure must preserve paths and protection", err)
	}
	if err := f.q.SetDomainAllowedIPs(ctx, db.SetDomainAllowedIPsParams{ID: d.ID}); err != nil {
		t.Fatal(err)
	}
	if rec := putSettings(f.h, f.writeTok, ref, domainBody(out, "exposed", false)); rec.Code != 409 {
		t.Fatalf("stale after UI protection change: %d", rec.Code)
	}
	if err := f.q.DeleteDomain(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: d.Host}); err != nil {
		t.Fatal(err)
	}
	if rec := putSettings(f.h, f.writeTok, ref, body); rec.Code != 409 {
		t.Fatalf("replacement: %d", rec.Code)
	}
}

func TestDomainSettingsAmbiguousAppPath(t *testing.T) {
	f := seedProvision(t)
	ctx := t.Context()
	svc := org.NewService(f.q)
	p, err := svc.CreateProject(ctx, f.orgID, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := svc.CreateEnvironment(ctx, p.ID, "prod")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: "web", Domain: "second.test", SourceType: "image", Image: "nginx", Tag: "latest", Port: 80}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RenameProject(ctx, p.ID, "proj"); err != nil {
		t.Fatal(err)
	}
	before := getSettings(t, f.h, f.readTok, itoaTest(f.appID), "prov-web.example.test")
	if rec := putSettings(f.h, f.writeTok, "proj/prod/web", domainBody(before, "exposed", true)); rec.Code != 400 || !strings.Contains(rec.Body.String(), "ambiguous") {
		t.Fatalf("ambiguous path: %d %s", rec.Code, rec.Body)
	}
}

func TestDomainSettingsCompetingPrimaries(t *testing.T) {
	f := seedProvision(t)
	ref := itoaTest(f.appID)
	var changes []string
	for _, host := range []string{"a.example.test", "b.example.test"} {
		if _, err := f.q.CreateDomain(t.Context(), db.CreateDomainParams{ApplicationID: f.appID, Host: host}); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{"a.example.test", "b.example.test"} {
		changes = append(changes, domainBody(getSettings(t, f.h, f.readTok, ref, host), "primary", true))
	}
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, body := range changes {
		go func() { results <- putSettings(f.h, f.writeTok, ref, body) }()
	}
	a, b := <-results, <-results
	if a.Code == 409 {
		a, b = b, a
	}
	var won api.DomainSettingsResult
	decodeInto(t, a, &won)
	app, err := f.q.GetApplication(t.Context(), f.appID)
	if err != nil || b.Code != 409 || app.Domain != won.Saved.Host || !won.Saved.Primary || won.PrimaryHost != app.Domain {
		t.Fatalf("winner=%+v loser=%d primary=%s err=%v", won, b.Code, app.Domain, err)
	}
	if rec := putSettings(f.h, f.writeTok, ref, domainBody(won, "redirect_to_primary", true)); rec.Code != 409 {
		t.Fatalf("redirect on primary: %d", rec.Code)
	}
}

type settingsEngine struct {
	noopEngine
	updates map[string]map[string]string
	fail    string
	writes  int
}

func (e *settingsEngine) ServiceLabels(_ context.Context, name string) (map[string]string, bool, error) {
	return e.updates[name], true, nil
}

func (e *settingsEngine) ServiceUpdateLabels(_ context.Context, name string, labels map[string]string) error {
	e.writes++
	if name == e.fail {
		return errors.New("fixture label failure")
	}
	e.updates[name] = labels
	return nil
}

func TestDomainSettingsRetryClosesPublicRoute(t *testing.T) {
	eng := &settingsEngine{updates: map[string]map[string]string{}}
	h, q, orgSvc, _, _ := buildDeployServer(t, nil, eng)
	f := seedAPISuccessFixture(t, q, orgSvc)
	const host = "public.example.test"
	if _, err := q.CreateDomain(t.Context(), db.CreateDomainParams{ApplicationID: f.appID, Host: host}); err != nil {
		t.Fatal(err)
	}
	service := docker.ServiceName(f.appID)
	change := func(before api.DomainSettingsResult, value bool) api.DomainSettingsResult {
		t.Helper()
		var out api.DomainSettingsResult
		decodeInto(t, putSettings(h, f.token, f.path, domainBody(before, "exposed", value)), &out)
		return out
	}
	open := change(getSettings(t, h, f.token, f.path, host), true)
	eng.fail = service
	closed := change(open, false)
	if !closed.Changed || closed.Saved.Exposed || closed.LabelSync != "failed" || eng.updates[service]["traefik.enable"] != "true" {
		t.Fatal("failed to reproduce stale public labels", closed)
	}
	eng.fail = ""
	if rec := putSettings(h, f.token, f.path, domainBody(open, "exposed", false)); rec.Code != 409 || eng.writes != 2 {
		t.Fatalf("stale retry: status=%d writes=%d", rec.Code, eng.writes)
	}
	for range 2 {
		retry := change(closed, false)
		if retry.Changed || retry.Revision != closed.Revision || retry.LabelSync != "requested" || eng.writes != 3 || eng.updates[service]["traefik.enable"] != "false" {
			t.Fatalf("retry: %+v writes=%d labels=%v", retry, eng.writes, eng.updates)
		}
	}
}

func TestDomainSettingsExactConfigHost(t *testing.T) {
	f := seedProvision(t)
	ctx := t.Context()
	const ref = "proj/prod/web"
	mixed, err := f.q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: "web.Example.test"})
	if err != nil {
		t.Fatal(err)
	}
	var config api.AppConfig
	decodeInto(t, apiDo(t, f.h, "GET", "/api/v1/apps/"+ref+"/config", f.readTok), &config)
	if len(config.Domains) != 2 || config.Domains[1].Host != mixed.Host {
		t.Fatal(config.Domains)
	}
	host := config.Domains[1].Host
	getSettings(t, f.h, f.readTok, ref, host)
	lower, err := f.q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: strings.ToLower(host)})
	if err != nil {
		t.Fatal(err)
	}
	before := getSettings(t, f.h, f.readTok, ref, host)
	body := domainBody(before, "host_tls", true)
	if rec := putSettings(f.h, f.writeTok, ref, strings.Replace(body, host, lower.Host, 1)); rec.Code != 409 {
		t.Fatalf("revision accepted for another row: %d", rec.Code)
	}
	var saved api.DomainSettingsResult
	decodeInto(t, putSettings(f.h, f.writeTok, ref, body), &saved)
	got, err := f.q.GetDomain(ctx, mixed.ID)
	if err != nil || !got.Tls || got.Host != host || saved.Saved.Host != host || !saved.Changed {
		t.Fatal("stored spelling or target changed", saved, err)
	}
	if other, err := f.q.GetDomain(ctx, lower.ID); err != nil || other.Tls {
		t.Fatal("lowercase alias changed", err)
	}
}

func TestDomainSettingsSharedTLSAndIngress(t *testing.T) {
	ctx := t.Context()
	eng := &settingsEngine{updates: map[string]map[string]string{}}
	h, q, orgSvc, pool, dep := buildDeployServer(t, nil, eng)
	f := seedAPISuccessFixture(t, q, orgSvc)
	app, err := q.GetApplication(ctx, f.appID)
	if err != nil {
		t.Fatal(err)
	}
	store := hostshare.NewStore(pool)
	const host = "shared.example.test"
	first, err := store.Add(ctx, hostshare.AddParams{AppID: f.appID, Host: host, Exposed: true})
	if err != nil {
		t.Fatal(err)
	}
	initial := getSettings(t, h, f.token, f.path, host)
	other, err := store.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: app.EnvironmentID, Name: "other", Domain: "other.test", SourceType: "image", Image: "nginx", Tag: "latest", Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Add(ctx, hostshare.AddParams{AppID: other.ID, Host: host, Exposed: true, Paths: []string{"/api"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec := putSettings(h, f.token, f.path, domainBody(initial, "host_tls", true)); rec.Code != 409 {
		t.Fatalf("new sibling: %d", rec.Code)
	}
	current := getSettings(t, h, f.token, f.path, host)
	if current.HostApps != 2 {
		t.Fatal(current)
	}
	for _, setting := range []string{"primary", "redirect_to_primary"} {
		if rec := putSettings(h, f.token, f.path, domainBody(current, setting, true)); rec.Code != 409 {
			t.Fatalf("shared %s: %d", setting, rec.Code)
		}
	}
	eng.fail = docker.ServiceName(f.appID)
	var saved api.DomainSettingsResult
	decodeInto(t, putSettings(h, f.token, f.path, domainBody(current, "host_tls", true)), &saved)
	if saved.LabelSync != "failed" || saved.Route != "unverified" || !saved.Changed || !saved.Saved.TLS {
		t.Fatal(saved)
	}
	if eng.writes != 2 || eng.updates[docker.ServiceName(other.ID)] == nil {
		t.Fatal("a failed sync skipped the other app")
	}
	eng.fail = ""
	var repaired api.DomainSettingsResult
	ref := itoaTest(other.ID)
	sibling := getSettings(t, h, f.token, ref, host)
	decodeInto(t, putSettings(h, f.token, ref, domainBody(sibling, "host_tls", true)), &repaired)
	if repaired.Changed || repaired.LabelSync != "requested" || eng.writes != 3 || getSettings(t, h, f.token, f.path, host).Revision != saved.Revision {
		t.Fatalf("shared TLS retry: %+v writes=%d", repaired, eng.writes)
	}
	for _, d := range []db.Domain{first, second} {
		stored, err := q.GetDomain(ctx, d.ID)
		if err != nil || !stored.Tls || stored.Paths != d.Paths || eng.updates[docker.ServiceName(d.ApplicationID)] == nil {
			t.Fatalf("sibling %d not updated: %v", d.ID, err)
		}
	}
	if _, err := store.SetViaRelay(ctx, first.ID, true); err != nil {
		t.Fatal(err)
	}
	owned := getSettings(t, h, f.token, f.path, host)
	if rec := putSettings(h, f.token, f.path, domainBody(owned, "host_tls", false)); rec.Code != 409 {
		t.Fatalf("via relay: %d", rec.Code)
	}
	if _, err := store.SetViaRelay(ctx, first.ID, false); err != nil {
		t.Fatal(err)
	}
	peer, err := q.CreateLinkPeer(ctx, db.CreateLinkPeerParams{Name: "test-peer", CertSha256: "aa"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO link_ingress_hosts(host,peer_id) VALUES ($1,$2)`, host, peer.ID); err != nil {
		t.Fatal(err)
	}
	reserved := getSettings(t, h, f.token, f.path, host)
	if rec := putSettings(h, f.token, f.path, domainBody(reserved, "exposed", false)); rec.Code != 409 {
		t.Fatalf("reserved: %d", rec.Code)
	}
	installed := server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, api.NewService(q, eng, dep))
	if rec := putSettings(installed, f.token, f.path, domainBody(reserved, "host_tls", false)); rec.Code != 423 {
		t.Fatalf("installed: %d", rec.Code)
	} else {
		assertAPIErrorCode(t, rec, "ingress_gateway_locked")
	}
	if rec := apiDo(t, installed, "GET", "/api/v1/apps/"+f.path+"/domain-settings?host="+host, f.token); rec.Code != 404 || rec.Body.String() != "404 page not found\n" {
		t.Fatalf("installed GET: %d %s", rec.Code, rec.Body)
	}
	sid := mcpInit(t, installed, f.token)
	listed := httptest.NewRecorder()
	installed.ServeHTTP(listed, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, f.token, sid))
	tools := string(decodeMCPEnvelope(t, listed).Result)
	if listed.Code != 200 || !strings.Contains(tools, "krill_whoami") || strings.Contains(tools, "krill_domain_settings") || strings.Contains(tools, "krill_set_domain") {
		t.Fatal("unexpected installed tool list", tools)
	}
	_, res := mcpCall(t, installed, f.token, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"krill_set_domain","arguments":{}}}`)
	if !res.IsError || !strings.HasPrefix(res.Content[0].Text, "ingress_gateway_locked:") {
		t.Fatal(res)
	}
	if got := getSettings(t, h, f.token, f.path, host); got.Revision != reserved.Revision {
		t.Fatal("blocked change persisted")
	}
}

func TestDomainSettingsMCP(t *testing.T) {
	_, q, orgSvc, pool := newDeployServer(t)
	f := seedAPISuccessFixture(t, q, orgSvc)
	const host = "alias.example.test"
	if _, err := q.CreateDomain(t.Context(), db.CreateDomainParams{ApplicationID: f.appID, Host: host}); err != nil {
		t.Fatal(err)
	}
	srv := server.New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgSvc, q, nil, nil, nil, nil)
	srv.SetHostShare(hostshare.NewStore(pool))
	svc := api.NewService(q, nil, nil)
	locked := true
	svc.SetDomainWriteLock(func(context.Context) (func(), error) {
		if locked {
			return nil, errors.New("fixture transition")
		}
		return func() {}, nil
	})
	srv.SetAPI(api.NewAuthenticator(q, orgSvc), svc)
	h := srv.Router()
	sid := mcpInit(t, h, f.token)
	call := func(name, fields string) mcpToolResult {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":%q,"arguments":{"app":%q,"host":%q%s}}}`, name, f.path, host, fields)
		code, result := mcpCall(t, h, f.token, sid, body)
		if code != 200 || len(result.Content) != 1 {
			t.Fatalf("%s: %d %+v", name, code, result)
		}
		return result
	}
	read := call("krill_domain_settings", "")
	var snapshot api.DomainSettingsResult
	if read.IsError || json.Unmarshal([]byte(read.Content[0].Text), &snapshot) != nil || snapshot.Revision == "" {
		t.Fatal(read)
	}
	fields := fmt.Sprintf(`,"expected_revision":%q,"setting":"redirect_to_primary","value":true`, snapshot.Revision)
	if rec := putSettings(h, f.token, f.path, domainBody(snapshot, "exposed", true)); rec.Code != http.StatusLocked {
		t.Fatalf("gateway transition did not fence the write: %d", rec.Code)
	}
	locked = false
	if res := call("krill_set_domain", fields); res.IsError {
		t.Fatal(res)
	}
	got := getSettings(t, h, f.token, f.path, host)
	if !got.Saved.RedirectToPrimary || got.Saved.Exposed {
		t.Fatal(got)
	}
	if res := call("krill_set_domain", fields); !res.IsError || !strings.HasPrefix(res.Content[0].Text, "conflict:") {
		t.Fatal(res)
	}
	if rec := putSettings(h, f.token, f.path, domainBody(got, "primary", true)); rec.Code != 409 {
		t.Fatalf("promoted redirect: %d", rec.Code)
	}
}
