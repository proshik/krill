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

func TestKrillCLIDBInstanceWire(t *testing.T) {
	dir := t.TempDir()
	buildCLI(t, dir)
	const uuid = "8b89b292-b4cc-4095-a74c-000000000001"
	const receipt = `{"instance_id":13,"request_id":"` + uuid + `","action":"stop","accepted_at":"2026-12-29T12:00:00Z","state":"succeeded"}`
	const summary = `{"id":13,"name":"cache","engine":"redis","version":"7","placement":"pinned","state":"running"}`
	detail := summary[:len(summary)-1] + `,"consumers":[],"consumers_truncated":false}`
	stdin := `{"confirm":true,"expected_revision":"` + strings.Repeat("a", 64) + `","request_id":"` + uuid + `"}`
	stop := []string{"stop-db-instance", "13"}
	operation := []string{"db-instance-operation", "13", uuid}
	get := []string{"db-instance", "13"}
	create := []string{"create-db-instance"}
	for _, tc := range []struct {
		name         string
		args         []string
		input, body  string
		status, exit int
	}{
		{"matching receipt", stop, stdin, receipt, 200, 0},
		{"verified no-op", stop, stdin, strings.Replace(receipt, "succeeded", "noop", 1), 200, 0},
		{"missing receipt", stop, stdin, "", 200, 4},
		{"missing acceptance time", stop, stdin, strings.Replace(receipt, `"accepted_at":"2026-12-29T12:00:00Z",`, "", 1), 200, 4},
		{"canonical UUID", operation, "", strings.Replace(receipt, uuid, strings.ToUpper(uuid), 1), 200, 0},
		{"wrong instance", stop, stdin, strings.Replace(receipt, ":13", ":91", 1), 200, 4},
		{"wrong action", stop, stdin, strings.Replace(receipt, `"stop"`, `"start"`, 1), 200, 4},
		{"wrong submission UUID", stop, stdin, strings.Replace(receipt, "000001", "000002", 1), 200, 4},
		{"wrong lookup UUID", operation, "", strings.Replace(receipt, "000001", "000002", 1), 200, 4},
		{"unknown state", stop, stdin, strings.Replace(receipt, "succeeded", "complete", 1), 200, 4},
		{"unknown outcome", stop, stdin, strings.Replace(receipt, "succeeded", "unknown", 1), 200, 4},
		{"pending", stop, stdin, strings.Replace(receipt, "succeeded", "accepted", 1), 202, 4},
		{"failed outcome", stop, stdin, strings.Replace(receipt, "succeeded", "failed", 1), 200, 1},
		{"duplicate", stop, stdin, `{"instance_id":91,` + receipt[1:], 200, 4},
		{"extra JSON", stop, stdin, receipt + ` {}`, 200, 4},
		{"wrong case key", stop, stdin, strings.Replace(receipt, `"action"`, `"ACTION"`, 1), 200, 4},
		{"gateway error", stop, stdin, `{"message":"wire-canary"}`, 502, 4},
		{"timeout", stop, stdin, "wire-canary", 408, 4},
		{"client closed", stop, stdin, "wire-canary", 499, 4},
		{"redirect", stop, stdin, "wire-canary", 307, 4},
		{"valid detail", get, "", detail, 200, 0},
		{"empty detail", get, "", `{}`, 200, 1},
		{"wrong detail ID", get, "", strings.Replace(detail, ":13", ":91", 1), 200, 1},
		{"missing detail flag", get, "", strings.Replace(detail, `,"consumers_truncated":false`, "", 1), 200, 1},
		{"duplicate nested key", get, "", strings.Replace(detail, `"consumers":[]`, `"consumers":[{"kind":"app","id":1,"id":2,"name":"web","project_id":1,"environment_id":1}]`, 1), 200, 1},
		{"valid create", create, `{}`, summary, 201, 0},
		{"partial create", create, `{}`, `{"id":6}`, 201, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/wire-canary")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer proxy.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(dir, "krill-cli"), tc.args...)
			cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=synthetic", "KRILL_SERVER=" + proxy.URL}
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader(tc.input)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit || calls.Load() != 1 || (tc.exit != 0 && stdout.Len() != 0) || strings.Contains(stderr.String(), "wire-canary") {
				t.Fatalf("exit want %d, got %v; requests %d, stdout %d bytes, stderr %q", tc.exit, err, calls.Load(), stdout.Len(), stderr.String())
			}
			if tc.exit == 4 && !strings.Contains(stderr.String(), "check the operation receipt") {
				t.Fatal("missing safe recovery instruction")
			}
		})
	}
}

func TestKrillCLIDBInstanceInterruptBeforeEOF(t *testing.T) {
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
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "krill-cli"), "stop-db-instance", "13")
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
			t.Fatal("interrupted input did not stop before submission", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CLI kept waiting for EOF after SIGINT")
	}
}
