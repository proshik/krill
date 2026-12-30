package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/secret"
)

const destinationAccessMarker = "destination-fixture-access"
const destinationSecretMarker = "destination-fixture-secret"

func destinationEncryption(t *testing.T) {
	t.Helper()
	secret.Init("destination-fixture-encryption")
	t.Cleanup(func() { secret.Init("") })
}

func destinationSink(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	requests := new(atomic.Int32)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodHead || !strings.Contains(r.Header.Get("Authorization"), "Credential="+destinationAccessMarker+"/") {
			t.Error("wanted only an authenticated HEAD")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/fixture-bucket" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(h.Close)
	return h, requests
}

func destinationFormData(endpoint string) url.Values {
	return url.Values{"name": {"primary"}, "endpoint": {endpoint}, "region": {"us-east-1"}, "bucket": {"fixture-bucket"}, "access_key": {destinationAccessMarker}, "secret_key": {destinationSecretMarker}}
}

func TestCreateDestinationSucceeds(t *testing.T) {
	destinationEncryption(t)
	h, q, orgs := newServer(t)
	uid := mkUser(t, q, "owner@example.com")
	o, err := orgs.CreateOrg(t.Context(), uid, "Org")
	if err != nil {
		t.Fatal(err)
	}
	cookie := loginAs(t, q, "owner@example.com")
	sink, requests := destinationSink(t)
	target := "/orgs/" + i64(o.ID) + "/destinations"
	form := destinationFormData(sink.URL)
	form.Set("return", "/orgs/"+i64(o.ID)+"/settings")
	for range 2 {
		rec := postForm(t, h, target, cookie, form)
		if rec.Code != http.StatusSeeOther || hasErrFlash(rec) || rec.Header().Get("Location") != form.Get("return") {
			t.Fatalf("expected successful return: %d %q", rec.Code, flashCookieValue(rec))
		}
	}
	form.Set("secret_key", "different-fixture-key")
	if rec := postForm(t, h, target, cookie, form); !hasErrFlash(rec) {
		t.Fatal("changed pair was not rejected")
	}
	rows, err := q.ListDestinationsByOrg(t.Context(), o.ID)
	if err != nil || len(rows) != 1 || requests.Load() != 1 {
		t.Fatalf("wanted one row and one HEAD: err=%v rows=%d HEAD=%d", err, len(rows), requests.Load())
	}
	a, ae := secret.Dec(rows[0].AccessKey)
	b, be := secret.Dec(rows[0].SecretKey)
	if ae != nil || be != nil || a != destinationAccessMarker || b != destinationSecretMarker || a == rows[0].AccessKey || b == rows[0].SecretKey {
		t.Fatal("exact encrypted pair was not preserved")
	}
}

func TestDestinationWithoutEncryptionNeverProbes(t *testing.T) {
	secret.Init("")
	h, q, orgs := newServer(t)
	uid := mkUser(t, q, "owner@example.com")
	o, err := orgs.CreateOrg(t.Context(), uid, "Org")
	if err != nil {
		t.Fatal(err)
	}
	sink, requests := destinationSink(t)
	rec := postForm(t, h, "/orgs/"+i64(o.ID)+"/destinations", loginAs(t, q, "owner@example.com"), destinationFormData(sink.URL))
	rows, err := q.ListDestinationsByOrg(t.Context(), o.ID)
	if !hasErrFlash(rec) || requests.Load() != 0 || err != nil || len(rows) != 0 {
		t.Fatalf("unsafe unencrypted creation: HEAD=%d rows=%d err=%v", requests.Load(), len(rows), err)
	}
}

func TestMemberCannotCreateDestination(t *testing.T) {
	h, q, orgSvc := newServer(t)
	ctx := context.Background()
	ownerID := mkUser(t, q, "owner@example.com")
	o, _ := orgSvc.CreateOrg(ctx, ownerID, "Org")
	memberID := mkUser(t, q, "member@example.com")
	if _, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: o.ID, UserID: memberID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	rec := postForm(t, h, "/orgs/"+i64(o.ID)+"/destinations", loginAs(t, q, "member@example.com"), destinationFormData(""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member create: %d", rec.Code)
	}
}

var destinationRevisionField = regexp.MustCompile(`name="expected_revision" value="([0-9a-f]{64})"`)

func TestDeleteUnreferencedDestination(t *testing.T) {
	h, q, orgs := newServer(t)
	uid := mkUser(t, q, "owner@example.com")
	o, _ := orgs.CreateOrg(t.Context(), uid, "Org")
	cookie := loginAs(t, q, "owner@example.com")
	row, err := q.CreateDestination(t.Context(), db.CreateDestinationParams{OrganizationID: o.ID, Name: "primary", Endpoint: "https://legacy-credential@example.com/?token=legacy-secret", Bucket: "fixture-bucket", Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	base := "/orgs/" + i64(o.ID) + "/destinations"
	req := httptest.NewRequest(http.MethodGet, base, nil)
	req.AddCookie(cookie)
	page := httptest.NewRecorder()
	h.ServeHTTP(page, req)
	if page.Code != 200 || strings.Contains(page.Body.String(), "legacy-credential") || strings.Contains(page.Body.String(), "legacy-secret") {
		t.Fatalf("unsafe legacy display: %d", page.Code)
	}
	rev := destinationRevisionField.FindStringSubmatch(page.Body.String())
	if len(rev) != 2 {
		t.Fatal("delete form has no revision")
	}
	path := base + "/" + i64(row.ID) + "/delete"
	if r := postForm(t, h, path, cookie, url.Values{"confirm_id": {i64(row.ID)}, "expected_revision": {strings.Repeat("0", 64)}}); !hasErrFlash(r) {
		t.Fatal("stale form was not refused")
	}
	if _, err := q.GetDestination(t.Context(), row.ID); err != nil {
		t.Fatal("stale form deleted the destination")
	}
	if r := postForm(t, h, path, cookie, url.Values{"confirm_id": {i64(row.ID)}, "expected_revision": {rev[1]}}); r.Code != 303 || hasErrFlash(r) {
		t.Fatalf("confirmed delete: %d", r.Code)
	}
	if _, err := q.GetDestination(t.Context(), row.ID); err == nil {
		t.Fatal("destination was not deleted")
	}
}

func TestDeleteDestinationCrossTenant404(t *testing.T) {
	h, q, orgs := newServer(t)
	a, _ := orgs.CreateOrg(t.Context(), mkUser(t, q, "a@example.com"), "A")
	b, _ := orgs.CreateOrg(t.Context(), mkUser(t, q, "b@example.com"), "B")
	row, err := q.CreateDestination(t.Context(), db.CreateDestinationParams{OrganizationID: a.ID, Name: "primary"})
	if err != nil {
		t.Fatal(err)
	}
	rec := postForm(t, h, "/orgs/"+i64(b.ID)+"/destinations/"+i64(row.ID)+"/delete", loginAs(t, q, "b@example.com"), url.Values{"confirm_id": {i64(row.ID)}, "expected_revision": {strings.Repeat("0", 64)}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant delete: %d", rec.Code)
	}
	if _, err := q.GetDestination(t.Context(), row.ID); err != nil {
		t.Fatal("foreign destination was deleted")
	}
}
