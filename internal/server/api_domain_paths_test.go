package server_test

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"net/http"
	"testing"
)

func TestDomainPathsReadAndLegacyTokenRefusals(t *testing.T) {
	f := seedProvision(t)
	const route = "/api/v1/apps/proj/prod/web/domain-paths"
	for _, token := range []string{f.readTok, f.writeTok, f.provTok} {
		r := apiDo(t, f.h, http.MethodGet, route+"?host=prov-web.example.test", token)
		var out struct {
			AppID    int64  `json:"app_id"`
			DomainID int64  `json:"domain_id"`
			Revision string `json:"revision"`
		}
		if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &out) != nil || out.AppID != f.appID || out.DomainID <= 0 || out.Revision == "" {
			t.Fatalf("read exact domain: HTTP %d %s", r.Code, r.Body)
		}
		for method, path := range map[string]string{http.MethodPut: "/domain-paths", http.MethodPost: "/domain-detach"} {
			r := apiDo(t, f.h, method, "/api/v1/apps/987654"+path, token)
			if r.Code != http.StatusForbidden {
				t.Fatalf("%s missing app with legacy level: HTTP %d, want 403 before target resolution", method, r.Code)
			}
		}
	}
}

func TestDomainPathsProtectedAssignments(t *testing.T) {
	h, q, orgs, pool, _ := buildDeployServer(t, nil, noopEngine{})
	f := seedProvisionOn(t, h, q, orgs)
	ctx := t.Context()
	owner, err := q.GetUserByEmail(ctx, "prov-owner@k.local")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: owner.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, q, owner.ID, f.orgID, api.LevelOperator)
	e := &linkEnv{h: h}
	path := "/apps/" + i64(f.appID)
	for _, tc := range []struct{ name, host, setup string }{
		{"panel", "panel.example.test", `INSERT INTO panel_gateway(secret,host,state) VALUES ('fixture-only','panel.example.test','pending')`},
		{"link relay", "relay.example.test", `INSERT INTO link_settings(role,link_host) VALUES ('relay','relay.example.test')`},
		{"ingress reservation", "ingress.example.test", `WITH peer AS (INSERT INTO link_peers(name,cert_sha256,cert_not_after) VALUES ('fixture','fixture-fingerprint', now()+interval '1 day') RETURNING id) INSERT INTO link_ingress_hosts(host,peer_id) SELECT 'ingress.example.test',id FROM peer`},
		{"via relay", "selected.example.test", `UPDATE domains SET via_relay=true WHERE host='selected.example.test'`},
		{"redirect", "redirect.example.test", `UPDATE domains SET redirect_to_primary=true WHERE host='redirect.example.test'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: tc.host, Paths: "/old"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, tc.setup); err != nil {
				t.Fatal(err)
			}
			rev := readNeighborRevision(t, e, op, f.appID, tc.host)
			prefix := fmt.Sprintf(`{"host":%q,"expected_domain_id":%d,"expected_revision":%q,`, tc.host, d.ID, rev)
			if w := linkREST(e, op, "PUT", path+"/domain-paths", prefix+`"mode":"prefixes","paths":["/new"]}`); w.Code != 409 {
				t.Fatalf("protected assignment was not refused: %d %s", w.Code, w.Body)
			}
			if tc.name != "redirect" {
				if w := linkREST(e, op, "POST", path+"/domain-detach", prefix+fmt.Sprintf(`"confirm_host":%q}`, tc.host)); w.Code != 409 {
					t.Fatalf("protected detach was not refused: %d %s", w.Code, w.Body)
				}
			}
			if got, err := q.GetDomain(ctx, d.ID); err != nil || got.Paths != "/old" {
				t.Fatal("protected domain changed", err)
			}
			if tc.name == "via relay" {
				if _, err := pool.Exec(ctx, `UPDATE domains SET via_relay=false WHERE id=$1`, d.ID); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	const primary = "prov-web.example.test"
	var before api.DomainAssignment
	decodeInto(t, linkREST(e, op, "GET", path+"/domain-paths?host="+primary, ""), &before)
	body := fmt.Sprintf(`{"host":%q,"expected_domain_id":%d,"expected_revision":%q,"confirm_host":%q}`, primary, before.DomainID, before.Revision, primary)
	if w := linkREST(e, op, "POST", path+"/domain-detach", body); w.Code != 409 {
		t.Fatalf("primary detach: %d %s", w.Code, w.Body)
	}
	const next = "next-primary.example.test"
	secondary, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: next})
	if err != nil {
		t.Fatal(err)
	}
	beforePromotion := getSettings(t, h, op, i64(f.appID), next)
	if w := putSettings(h, op, i64(f.appID), domainBody(beforePromotion, "primary", true)); w.Code != 200 {
		t.Fatalf("promote: HTTP %d %s", w.Code, w.Body)
	}
	staleDetach := fmt.Sprintf(`{"host":%q,"expected_domain_id":%d,"expected_revision":%q,"confirm_host":%q}`, next, secondary.ID, beforePromotion.Revision, next)
	if w := linkREST(e, op, "POST", path+"/domain-detach", staleDetach); w.Code != 409 {
		t.Fatalf("detach after primary move: HTTP %d %s", w.Code, w.Body)
	}
	if promoted, err := q.GetDomain(ctx, secondary.ID); err != nil || !promoted.IsPrimary {
		t.Fatal("stale removal changed the new primary", err)
	}
	for i, otherHost := range []string{"Case.example.test", "same.example.test"} {
		host := strings.ToLower(otherHost)
		d, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: f.appID, Host: host, Paths: "/old"})
		if err != nil {
			t.Fatal(err)
		}
		var env int64
		if err := pool.QueryRow(ctx, `INSERT INTO environments(project_id,name,slug) SELECT project_id,$1,$1 FROM environments WHERE id=$2 RETURNING id`, fmt.Sprintf("env-%d", i), f.envID).Scan(&env); err != nil {
			t.Fatal(err)
		}
		a, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env, SourceType: "image", Name: "foreign", Domain: fmt.Sprintf("other-%d.example.test", i), Port: 80})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: a.ID, Host: otherHost, Paths: "/remote"}); err != nil {
			t.Fatal(err)
		}
		rev := readNeighborRevision(t, e, op, f.appID, host)
		body := fmt.Sprintf(`{"host":%q,"expected_domain_id":%d,"expected_revision":%q,"mode":"prefixes","paths":["/new"]}`, host, d.ID, rev)
		if w := linkREST(e, op, "PUT", path+"/domain-paths", body); w.Code != 409 || strings.Contains(w.Body.String(), "foreign") || strings.Contains(w.Body.String(), "remote") {
			t.Fatalf("legacy or foreign claim: %d %s", w.Code, w.Body)
		}
	}
}
