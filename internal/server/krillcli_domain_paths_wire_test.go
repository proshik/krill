package server_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestKrillCLIDomainPathsWire(t *testing.T) {
	dir := t.TempDir()
	buildCLI(t, dir)
	rev := strings.Repeat("a", 64)
	args := []string{"detach-domain", "13", "alias.example.test", "--expected-domain-id", "17", "--expected-revision", rev, "--confirm-host", "alias.example.test"}
	const receipt = `{"app_id":13,"domain_id":17,"host":"alias.example.test","removed":true,"label_sync":"requested","route":"unverified"}`
	for _, tc := range []struct {
		name                string
		status, exit, calls int
		body                string
		extra               []string
	}{
		{"verified receipt", 200, 0, 1, receipt, nil},
		{"other domain", 200, 4, 1, strings.Replace(receipt, `:17`, `:18`, 1), nil},
		{"missing field", 200, 4, 1, strings.Replace(receipt, `,"removed":true`, "", 1), nil},
		{"duplicate", 200, 4, 1, receipt[:len(receipt)-1] + `,"route":"unverified"}`, nil},
		{"case variation", 200, 4, 1, strings.Replace(receipt, `"host"`, `"Host"`, 1), nil},
		{"extra JSON", 200, 4, 1, receipt + `{}`, nil},
		{"redirect", 307, 4, 1, "wire-sentinel", nil},
		{"timeout", 408, 4, 1, "wire-sentinel", nil},
		{"closed", 499, 4, 1, "wire-sentinel", nil},
		{"gateway", 502, 4, 1, "wire-sentinel", nil},
		{"proxy conflict", 409, 4, 1, "<html>wire-sentinel</html>", nil},
		{"wrong conflict code", 409, 4, 1, `{"code":"forbidden","message":"wire-sentinel","request_id":"fixture"}`, nil},
		{"partial conflict", 409, 4, 1, `{"code":"conflict","message":"wire-sentinel"}`, nil},
		{"duplicate conflict field", 409, 4, 1, `{"code":"conflict","code":"conflict","message":"wire-sentinel","request_id":"fixture"}`, nil},
		{"verified conflict", 409, 3, 1, `{"code":"conflict","message":"wire-sentinel","request_id":"fixture"}`, nil},
		{"duplicate flag", 200, 2, 0, receipt, []string{"--expected-domain-id", "17"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "POST" || r.URL.Path != "/api/v1/apps/13/domain-detach" {
					t.Error("unexpected request or replay")
				}
				if strings.HasPrefix(tc.body, "{") {
					w.Header().Set("Content-Type", "application/json")
				}
				w.Header().Set("Location", "/wire-sentinel")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer proxy.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(dir, "krill-cli"), append(append([]string{}, args...), tc.extra...)...)
			cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=synthetic", "KRILL_SERVER=" + proxy.URL}
			cmd.Dir = dir
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit || int(calls.Load()) != tc.calls || tc.exit != 0 && stdout.Len() != 0 || strings.Contains(stderr.String(), "wire-sentinel") {
				t.Fatalf("exit %d expected, got %v; requests %d; stderr %q", tc.exit, err, calls.Load(), stderr.String())
			}
			if tc.exit == 4 && !strings.Contains(stderr.String(), "read current state") {
				t.Fatal("missing safe recovery instruction")
			}
		})
	}
}

func TestKrillCLIDomainPathsInterruptBeforeEOF(t *testing.T) {
	dir := t.TempDir()
	buildCLI(t, dir)
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer proxy.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err := io.WriteString(w, "{"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "krill-cli"), "set-domain-paths", "13")
	cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=synthetic", "KRILL_SERVER=" + proxy.URL}
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r, &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	defer func() {
		if !waited {
			cancel()
			<-done
		}
	}()
	poll := []unix.PollFd{{Fd: int32(r.Fd()), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(poll, 10)
		if ctx.Err() != nil || err != nil && err != unix.EINTR {
			t.Fatal("CLI did not start reading stdin")
		}
		if err == nil && n == 0 {
			break
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		waited = true
		if err == nil || cmd.ProcessState.ExitCode() != 1 || calls.Load() != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "context canceled") {
			t.Fatal("interrupted input reached submission", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CLI kept waiting for EOF after SIGINT")
	}
}
