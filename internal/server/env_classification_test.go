package server_test

import (
	"context"
	"encoding/json"
	"net/url"
	"reflect"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
)

func TestEnvClassificationPersistsWithoutChangingText(t *testing.T) {
	s := newShareEnv(t)
	ctx := context.Background()
	raw := "# Keep this comment\n PUBLIC =  ordinary  \nTOKEN=secret=value\n"
	if err := s.q.UpdateApplicationEnv(ctx, db.UpdateApplicationEnvParams{ID: s.webID, EnvText: raw}); err != nil {
		t.Fatal(err)
	}
	check := func(want []string) {
		t.Helper()
		app, err := s.q.GetApplication(ctx, s.webID)
		if err != nil {
			t.Fatal(err)
		}
		if app.EnvText != raw {
			t.Fatalf("environment text changed: %q", app.EnvText)
		}
		b, err := json.Marshal(app)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		var keys []string
		if err := json.Unmarshal(fields["env_public_keys"], &keys); err != nil {
			t.Fatalf("missing public-key classification: %v", err)
		}
		if !reflect.DeepEqual(keys, want) {
			t.Fatalf("public keys = %v, want %v", keys, want)
		}
	}
	check([]string{}) // Legacy and unknown keys must remain secret.
	for _, keys := range []string{"PUBLIC\nMISSING", "", "TOKEN"} {
		rec := postForm(t, s.h, s.webURL+"/env", s.cookie, url.Values{"expected_revision": {formRevision(t, s.h, s.webURL, s.cookie, "variables")}, "env": {raw}, "env_public_keys": {keys}})
		if hasErrFlash(rec) {
			t.Fatal("environment save refused")
		}
		want := []string{}
		if keys != "" {
			if keys == "TOKEN" {
				want = []string{"TOKEN"}
			} else {
				want = []string{"PUBLIC"}
			}
		}
		check(want)
	}
	other, err := s.q.GetApplication(ctx, s.apiID)
	if err != nil {
		t.Fatal(err)
	}
	if other.EnvText != "" {
		t.Fatal("changed another application")
	}
}

func TestSaveEnvOldClientDoesNotReviveStalePublicKeys(t *testing.T) {
	s := newShareEnv(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name     string
		explicit bool
		want     []string
	}{
		{name: "old client", want: []string{"PUBLIC"}},
		{name: "explicit classification", explicit: true, want: []string{"TOKEN"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.q.UpdateApplicationEnvClassified(ctx, db.UpdateApplicationEnvClassifiedParams{
				ID: s.webID, EnvText: "PUBLIC=ordinary", EnvPublicKeys: []string{"PUBLIC", "TOKEN"},
			}); err != nil {
				t.Fatal(err)
			}
			raw := "PUBLIC=updated\nTOKEN=new-secret"
			form := url.Values{"expected_revision": {formRevision(t, s.h, s.webURL, s.cookie, "variables")}, "env": {raw}}
			if tc.explicit {
				form.Set("env_public_keys", "TOKEN")
			}
			rec := postForm(t, s.h, s.webURL+"/env", s.cookie, form)
			if hasErrFlash(rec) {
				t.Fatal("environment save refused")
			}
			app, err := s.q.GetApplication(ctx, s.webID)
			if err != nil {
				t.Fatal(err)
			}
			if app.EnvText != raw {
				t.Fatal("environment text changed")
			}
			if !reflect.DeepEqual(app.EnvPublicKeys, tc.want) {
				t.Fatalf("public keys = %v, want %v", app.EnvPublicKeys, tc.want)
			}
		})
	}
}

func TestPanelDraftNamesAndClassification(t *testing.T) {
	f := runtimeServer(t)
	h := f.Config.Handler
	ctx := t.Context()
	edit := func(rev, raw, keys string, wantError bool) {
		t.Helper()
		rec := postForm(t, h, f.ui+"/env", f.cookie, url.Values{"expected_revision": {rev}, "env": {raw}, "env_public_keys": {keys}})
		if rec.Code != 303 || hasErrFlash(rec) != wantError {
			t.Fatal("unexpected variables result", rec.Code)
		}
	}
	rev := formRevision(t, h, f.ui, f.cookie, "variables")
	chain, err := f.q.GetApplicationChain(ctx, f.id)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := f.q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: f.orgID, Name: "store", AppName: "krill-store", Engine: "minio", Image: "minio"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.CreateDBLink(ctx, db.CreateDBLinkParams{ApplicationID: f.id, InstanceID: &inst.ID, VarName: "STORE", Field: "host"}); err != nil {
		t.Fatal(err)
	}
	bucket, err := f.q.CreateS3Bucket(ctx, db.CreateS3BucketParams{InstanceID: inst.ID, EnvironmentID: chain.EnvID, Name: "assets"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.CreateBucketLink(ctx, db.CreateBucketLinkParams{ApplicationID: f.id, BucketID: bucket.ID, VarName: "BUCKET", Field: "bucket"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"STORE=", "BUCKET=canary", "A=1\n A =2"} {
		edit(rev, bad, "", true)
	}
	if f.revision(t) != rev {
		t.Fatal("link/duplicate refusal changed revision")
	}
	raw := "# keep\nA=one\nB=two"
	edit(rev, raw, "A", false)
	rev = formRevision(t, h, f.ui, f.cookie, "variables")
	for _, fields := range []url.Values{{}, {"env": {"", "A=other"}}, {"env": {raw}, "env_public_keys": {"A", "B"}}} {
		fields.Set("expected_revision", rev)
		if rec := postForm(t, h, f.ui+"/env", f.cookie, fields); !hasErrFlash(rec) || f.revision(t) != rev {
			t.Fatal("ambiguous or incomplete form overwrote variables")
		}
	}
	edit(rev, raw, "B", false)
	edit(rev, raw, "A", true)
	a, err := f.q.GetApplication(ctx, f.id)
	if err != nil || a.EnvText != raw || !reflect.DeepEqual(a.EnvPublicKeys, []string{"B"}) {
		t.Fatal("stale classification won", err)
	}
}
