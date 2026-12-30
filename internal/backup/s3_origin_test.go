package backup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestStateS3GuardedProbe(t *testing.T) {
	var probes atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/fixture-state" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		probes.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer h.Close()
	d := Destination{Endpoint: h.URL, Region: "us-east-1", Bucket: "fixture-state", GuardOrigin: true, AccessKey: "synthetic-access", SecretKey: "synthetic-secret"}
	denied := errors.New("fixture grant expired")
	if err := CheckAccessGuarded(t.Context(), d, true, func(context.Context) error { return denied }); !errors.Is(err, denied) || probes.Load() != 0 {
		t.Fatalf("denied probe: error %v, requests %d", err, probes.Load())
	}
	if err := CheckAccessGuarded(t.Context(), d, true, func(context.Context) error { return nil }); err == nil || probes.Load() != 1 {
		t.Fatalf("failed probe must not be retried: error %v, requests %d", err, probes.Load())
	}
}

func TestStateS3ImplicitOriginCannotChangeWithAWSConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("AWS_ENDPOINT_URL_S3", "")
	t.Setenv("AWS_USE_FIPS_ENDPOINT", "false")
	t.Setenv("AWS_USE_DUALSTACK_ENDPOINT", "false")
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	d := Destination{Region: "us-east-1", Bucket: "fixture-state", GuardOrigin: true, AccessKey: "synthetic-access", SecretKey: "synthetic-secret"}
	if _, err := clientFor(t.Context(), d, false); err != nil {
		t.Fatalf("unambiguous regional AWS endpoint: %v", err)
	}
	t.Run("legacy endpoint override", func(t *testing.T) {
		t.Setenv("AWS_ENDPOINT_URL_S3", "https://storage.example.test")
		if _, err := clientFor(t.Context(), d, false); err == nil {
			t.Fatal("an implicit AWS address could silently replace the old configured origin")
		}
	})
	t.Run("legacy ambient region", func(t *testing.T) {
		t.Setenv("AWS_REGION", "eu-west-1")
		d.Region = ""
		if _, err := clientFor(t.Context(), d, false); err == nil {
			t.Fatal("an unversioned ambient region could silently move the old credentials")
		}
	})
}
