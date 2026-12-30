package backup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proshik/krill/internal/netguard"
)

func TestDestinationRuntimeSanitizesAndGuardsRequests(t *testing.T) {
	var seen atomic.Int32
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>fixture echo of secret material</Message></Error>`)
	}))
	defer fixture.Close()
	d := Destination{Endpoint: fixture.URL, Region: "us-east-1", Bucket: "fixture-bucket", AccessKey: "fixture-id", SecretKey: "fixture-key", TenantStorage: true}
	if _, err := List(t.Context(), d, "", false); !errors.Is(err, netguard.ErrBlocked) || seen.Load() != 0 {
		t.Fatalf("private address did not fail closed: err=%v requests=%d", err, seen.Load())
	}
	if _, err := List(t.Context(), d, "", true); err != ErrStorageAccess || seen.Load() != 1 {
		t.Fatalf("tenant list returned unsanitized error or unexpected request count: err=%v requests=%d", err, seen.Load())
	}
}

func TestDestinationProbeDeadline(t *testing.T) {
	cancelled := make(chan struct{})
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(cancelled)
	}))
	defer fixture.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	d := Destination{Endpoint: fixture.URL, Region: "us-east-1", Bucket: "fixture-bucket", AccessKey: "fixture-id", SecretKey: "fixture-key"}
	if err := CheckDestinationAccess(ctx, d, true, func(context.Context) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("HEAD deadline was not preserved: %v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("abandoned HEAD remained active")
	}
}

func TestDestinationProbeRefusesRedirect(t *testing.T) {
	var redirected atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/fixture-bucket" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Location", other.URL+"/fixture-bucket")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	target := Destination{Endpoint: origin.URL, Region: "us-east-1", Bucket: "fixture-bucket", AccessKey: "fixture-id", SecretKey: "fixture-key"}
	err := CheckDestinationAccess(context.Background(), target, true, func(context.Context) error { return nil })
	if err == nil || strings.Contains(fmt.Sprint(err), other.URL) || redirected.Load() != 0 {
		t.Fatalf("redirect not safely refused: err=%v requests=%d", err, redirected.Load())
	}
}
