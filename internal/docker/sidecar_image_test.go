package docker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker/docker/client"
)

func TestEnsureImageOn(t *testing.T) {
	const digest = "sha256:9532d8c39891ca2ecde4d30d7710e01fb739c87a8b9299685c63704296b16028"
	const ref = "busybox:1.37.0@" + digest
	for _, tc := range []struct {
		name       string
		inspect    int
		pullResult string
		stillGone  bool
		wantErr    string
	}{
		{name: "cached digest", inspect: 200},
		{name: "inspect denied", inspect: 403, wantErr: "access denied"},
		{name: "cancelled inspect"},
		{name: "missing digest", inspect: 404, pullResult: `{"status":"Downloaded"}`},
		{name: "pull error after progress", inspect: 404, pullResult: `{"errorDetail":{"message":"pull failed"}}`, wantErr: "pull failed"},
		{name: "plain pull error", inspect: 404, pullResult: `{"error":"registry unavailable"}`, wantErr: "registry unavailable"},
		{name: "truncated pull", inspect: 404, pullResult: `{"status":`, wantErr: "unexpected EOF"},
		{name: "missing after pull", inspect: 404, pullResult: `{"status":"Downloaded"}`, stillGone: true, wantErr: "no such image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var pulls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v1.47") {
				case "GET /images/json":
					fmt.Fprint(w, `[]`) // Docker 28 can omit a cached tag@digest from the filtered list.
				case "GET /images/" + ref + "/json":
					switch {
					case tc.inspect == 0:
						cancel()
					case tc.inspect == 403:
						w.WriteHeader(403)
						fmt.Fprint(w, `{"message":"access denied"}`)
					case tc.inspect == 404 && (pulls.Load() == 0 || tc.stillGone):
						w.WriteHeader(404)
						fmt.Fprint(w, `{"message":"no such image"}`)
					default:
						fmt.Fprint(w, `{"Id":"image"}`)
					}
				case "POST /images/create":
					pulls.Add(1)
					if q := r.URL.Query(); q.Get("fromImage") != "docker.io/library/busybox" || q.Get("tag") != digest {
						t.Errorf("wrong pull reference: %v", q)
					}
					fmt.Fprintln(w, `{"status":"Downloading"}`)
					fmt.Fprint(w, tc.pullResult)
				default:
					t.Errorf("unexpected Docker request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cli, err := client.NewClientWithOpts(client.WithHost(srv.URL), client.WithVersion("1.47"))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			err = ensureImageOn(ctx, cli, ref)
			var wantPulls int32
			if tc.inspect == 404 {
				wantPulls = 1
			}
			if n := pulls.Load(); n != wantPulls {
				t.Errorf("pulls = %d, want %d", n, wantPulls)
			}
			switch {
			case tc.inspect == 0:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("expected cancellation, got %v", err)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error = %v, want %q", err, tc.wantErr)
				}
			case err != nil:
				t.Fatal(err)
			}
		})
	}
}
