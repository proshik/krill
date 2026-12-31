package server_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestKrillCLIMemberLostReceiptDoesNotReplay(t *testing.T) {
	dir := t.TempDir()
	cli := buildCLI(t, dir)
	revision := strings.Repeat("a", 64)
	input := `{"expected_revision":"` + revision + `","confirm":true}`
	for _, name := range []string{"redirect", "timeout", "disconnect", "upstream", "wrong target", "missing correlation", "proxy conflict", "uncorrelated bearer refusal", "correlated conflict", "duplicate field", "trailing json"} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if name != "missing correlation" && name != "proxy conflict" && name != "uncorrelated bearer refusal" {
					w.Header().Set("Krill-Member-Request", r.Header.Get("Krill-Member-Request"))
				}
				switch name {
				case "proxy conflict", "uncorrelated bearer refusal", "correlated conflict":
					w.WriteHeader(409)
					_, _ = w.Write([]byte(`{"code":"conflict","message":"fixture conflict","request_id":"synthetic"}`))
					return
				case "redirect":
					w.Header().Set("Location", "/not-a-target")
					w.WriteHeader(307)
					return
				case "timeout":
					w.WriteHeader(408)
					return
				case "disconnect":
					w.WriteHeader(499)
					return
				case "upstream":
					w.WriteHeader(502)
					return
				}
				id := "42"
				if name == "wrong target" {
					id = "43"
				}
				body := `{"member_id":` + id + `,"revision":"` + revision + `","role":"member","changed":true,"removed":true}`
				if name == "duplicate field" {
					body = strings.Replace(body, `"removed":true`, `"removed":false,"removed":true`, 1)
				}
				if name == "trailing json" {
					body += `{}`
				}
				_, _ = w.Write([]byte(body))
			}))
			defer live.Close()
			exit := 4
			if name == "correlated conflict" {
				exit = 3
			}
			cli(t, live.URL, "synthetic-token", input, exit, "members", "remove", "42")
			if got := requests.Load(); got != 1 {
				t.Fatalf("ambiguous write sent %d requests", got)
			}
		})
	}
	t.Run("interrupt before EOF", func(t *testing.T) {
		var requests atomic.Int32
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(500) }))
		defer h.Close()
		cmd := exec.CommandContext(t.Context(), filepath.Join(dir, "krill-cli"), "members", "remove", "42")
		cmd.Env = []string{"HOME=" + dir, "KRILL_SERVER=" + h.URL, "KRILL_TOKEN=synthetic-token"}
		pipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pipe.Close()
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		if _, err := pipe.Write([]byte(input)); err != nil {
			_ = cmd.Process.Kill()
			<-done
			t.Fatal(err)
		}
		select {
		case <-done:
			t.Fatal("mutation did not wait for EOF")
		case <-time.After(120 * time.Millisecond):
		}
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			_ = cmd.Process.Kill()
			<-done
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("interrupted command succeeded")
			}
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Fatal("interrupted command waited for EOF")
		}
		if requests.Load() != 0 {
			t.Fatal("interrupted command submitted a request")
		}
	})
}
