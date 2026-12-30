package server_test

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/testutil"
)

func assertDestinationNoSecrets(t *testing.T, text string) {
	t.Helper()
	for _, marker := range []string{destinationAccessMarker, destinationSecretMarker, "enc:v1:"} {
		if strings.Contains(text, marker) {
			t.Fatal("destination output contained credential material")
		}
	}
}

func TestDestinationBearerFreshTLS(t *testing.T) {
	const child = "KRL082_BEARER_TLS_CHILD"
	if os.Getenv(child) == "1" {
		dsn, err := io.ReadAll(os.Stdin)
		if err != nil {
			t.Fatal("could not read fixture database connection")
		}
		pool, err := pgxpool.New(t.Context(), string(dsn))
		if err != nil {
			t.Fatal("could not open fixture database")
		}
		defer pool.Close()
		checkDestinationBearerFreshTLS(t, pool)
		return
	}
	pool := testutil.NewTestDB(t)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The test's fallback trust store must not affect any other test or the host.
	home := t.TempDir()
	cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestDestinationBearerFreshTLS$", "-test.v")
	cmd.Env = []string{child + "=1", "HOME=" + home, "TMPDIR=" + home, "GODEBUG=x509usefallbackroots=1"}
	cmd.Stdin = strings.NewReader(pool.Config().ConnString())
	log, err := cmd.CombinedOutput()
	assertDestinationNoSecrets(t, string(log))
	if err != nil {
		t.Fatalf("isolated bearer test failed: %v\n%s", err, log)
	}
}

func checkDestinationBearerFreshTLS(t *testing.T, pool *pgxpool.Pool) {
	destinationEncryption(t)
	e, orgID, uid := destinationServerWithPool(t, pool, true, true)
	var heads atomic.Int32
	s3 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heads.Add(1)
		if r.TLS == nil || r.Method != http.MethodHead || r.URL.Path != "/fixture-bucket" ||
			!strings.Contains(r.Header.Get("Authorization"), "Credential="+destinationAccessMarker+"/") {
			t.Error("expected one authenticated HeadBucket over TLS to the confirmed bucket")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		rows, err := e.q.ListDestinationsByOrg(r.Context(), orgID)
		if err != nil || len(rows) != 0 {
			t.Error("destination must not be persisted before the S3 check")
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer s3.Close()
	roots := x509.NewCertPool()
	roots.AddCert(s3.Certificate())
	x509.SetFallbackRoots(roots)
	live := httptest.NewTLSServer(e.h)
	defer live.Close()
	operator := issueAPIToken(t, e.q, uid, orgID, api.LevelOperator)
	read := issueAPIToken(t, e.q, uid, orgID, api.LevelRead)
	do := func(method, path, token string, input any, status int) []byte {
		t.Helper()
		var payload []byte
		if input != nil {
			var err error
			payload, err = json.Marshal(input)
			if err != nil {
				t.Fatal("could not encode fixture request")
			}
		}
		req, err := http.NewRequestWithContext(t.Context(), method, live.URL+"/api/v1"+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if input != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := live.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		assertDestinationNoSecrets(t, string(body))
		if err != nil || res.StatusCode != status || res.TLS == nil || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got status %d, want %d (read error: %v)", method, path, res.StatusCode, status, err)
		}
		return body
	}
	input := api.DestinationTarget{Name: "  primary  ", Endpoint: s3.URL + "/", Region: "us-east-1", Bucket: "fixture-bucket"}
	want := api.DestinationTarget{Name: "primary", Endpoint: s3.URL, Region: "us-east-1", Bucket: "fixture-bucket"}
	var preview api.DestinationPreview
	if err := json.Unmarshal(do(http.MethodPost, destinationRESTPath+"/preview", operator, input, http.StatusOK), &preview); err != nil || preview.OrgID != orgID || preview.DestinationTarget != want || preview.Confirmation == "" || heads.Load() != 0 {
		t.Fatal("preview did not normalize the target without a storage request")
	}
	var parallelPreview api.DestinationPreview
	if err := json.Unmarshal(do(http.MethodPost, destinationRESTPath+"/preview", operator, input, http.StatusOK), &parallelPreview); err != nil || parallelPreview.Confirmation == "" || parallelPreview.Confirmation == preview.Confirmation {
		t.Fatal("second preview did not issue a separate confirmation")
	}
	apply := api.DestinationApply{DestinationTarget: preview.DestinationTarget, Confirmation: preview.Confirmation,
		DestinationCredentials: api.DestinationCredentials{AccessKey: destinationAccessMarker, SecretKey: destinationSecretMarker}}
	var out api.DestinationCreated
	if err := json.Unmarshal(do(http.MethodPost, destinationRESTPath, operator, apply, http.StatusOK), &out); err != nil || out.ID <= 0 || !out.Created || out.OrgID != orgID || out.DestinationTarget != want || heads.Load() != 1 {
		t.Fatal("protected apply did not return the created destination after exactly one HEAD")
	}
	var view api.DestinationView
	if err := json.Unmarshal(do(http.MethodGet, destinationRESTPath+"/"+i64(out.ID), read, nil, http.StatusOK), &view); err != nil || view.ID != out.ID || !view.Ready || view.Revision == "" || view.DestinationTarget != want || view.Databases != 0 || view.Volumes != 0 || view.Buckets != 0 {
		t.Fatal("read token did not see the freshly created destination's safe metadata")
	}
	rows, err := e.q.ListDestinationsByOrg(t.Context(), orgID)
	if err != nil || len(rows) != 1 || rows[0].ID != out.ID {
		t.Fatal("protected apply did not persist exactly one scoped row")
	}
	a, ae := secret.Dec(rows[0].AccessKey)
	b, be := secret.Dec(rows[0].SecretKey)
	if ae != nil || be != nil || a != destinationAccessMarker || b != destinationSecretMarker ||
		!strings.HasPrefix(rows[0].AccessKey, "enc:v1:") || !strings.HasPrefix(rows[0].SecretKey, "enc:v1:") {
		t.Fatal("protected apply did not persist both keys encrypted")
	}
	var replay api.DestinationCreated
	if err := json.Unmarshal(do(http.MethodPost, destinationRESTPath, operator, apply, http.StatusOK), &replay); err != nil || replay.ID != out.ID || replay.Created || heads.Load() != 1 {
	}
	panelDelete := "/orgs/" + i64(orgID) + "/destinations/" + i64(out.ID) + "/delete"
	cookie := loginAs(t, e.q, "destination-owner@example.com")
	deleted := postForm(t, e.h, panelDelete, cookie, url.Values{"confirm_id": {i64(out.ID)}, "expected_revision": {view.Revision}})
	if deleted.Code != http.StatusSeeOther || hasErrFlash(deleted) {
		t.Fatal("cookie panel did not delete the unused destination")
	}
	apply.Confirmation = parallelPreview.Confirmation
	do(http.MethodPost, destinationRESTPath, operator, apply, http.StatusConflict)
	if rows, err := e.q.ListDestinationsByOrg(t.Context(), orgID); err != nil || len(rows) != 0 || heads.Load() != 1 {
		t.Fatal("an unused confirmation resurrected a destination deleted in the panel")
	}
}
