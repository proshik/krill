package server_test

import (
	"bytes"
	"context"
	"fmt"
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

func TestKrillCLIWorkspaceDescriptionInterruptBeforeEOF(t *testing.T) {
	dir := t.TempDir()
	buildCLI(t, dir)
	var posts atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer proxy.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err := io.WriteString(w, "description-canary"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "krill-cli"), "create-project", "Test", "--description-file", "-")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=synthetic", "KRILL_SERVER=" + proxy.URL}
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
		n, err := unix.Poll(poll, 0)
		ctxErr := ctx.Err()
		if err == unix.EINTR && ctxErr == nil {
			continue
		}
		if err != nil || ctxErr != nil {
			t.Fatal("CLI did not read stdin", err, ctxErr)
		}
		if n == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		waited = true
		if err == nil || cmd.ProcessState.ExitCode() != 1 || posts.Load() != 0 || stdout.Len() != 0 ||
			!strings.Contains(stderr.String(), "context canceled") || strings.Contains(stderr.String(), "outcome unknown") ||
			strings.Contains(stderr.String(), "description-canary") {
			t.Fatal("interrupted input did not stop safely before submission", err)
		}
	case <-timer.C:
		t.Fatal("CLI kept waiting for EOF after SIGINT")
	}
}

func TestKrillCLIWorkspaceRejectsInvalidReceiptsAndReplays(t *testing.T) {
	dir := t.TempDir()
	buildCLI(t, dir)
	const id = "9007199254740993"
	rev, next := strings.Repeat("a", 64), strings.Repeat("b", 64)
	rename := []string{"rename-project", id, "New", "--expected-revision", rev}
	path := "/api/v1/projects/" + id + "/rename"
	valid := fmt.Sprintf(`{"id":%s,"project_id":%s,"name":"New","slug":"old","path":["New"],"revision":%q,"changed":true}`, id, id, next)
	env := []string{"create-environment", "010", "staging", "--expected-revision", rev}
	envPath := "/api/v1/projects/10/environments"
	envReceipt := fmt.Sprintf(`{"id":13,"project_id":10,"name":"staging","slug":"staging","path":["  Projet/東京  ","staging"],"revision":%q,"created":true}`, rev)
	for _, tc := range []struct {
		name         string
		args         []string
		path, body   string
		status, exit int
	}{
		{"decimal selector", []string{"workspace", "--project-id=010"}, "/api/v1/workspace?project_id=10", `{"organization_id":1,"status_source":"stored","projects":[{"id":10,"name":"New","slug":"old","path":["New"],"revision":"` + next + `","environments":[]}],"project_count":1,"environment_count":0,"applications":0,"systems":0,"databases":0,"buckets":0}`, 200, 0},
		{"duplicate selector", []string{"workspace", "--project-id=1", "--project-id=2"}, "", "", 0, 2},
		{"hex selector", []string{"workspace", "--project-id=0x10"}, "", "", 0, 2},
		{"signed selector", []string{"workspace-search", "name", "--project-id=+10"}, "", "", 0, 2},
		{"large ID", rename, path, valid, 200, 0},
		{"wrong ID", rename, path, strings.Replace(valid, id, "9007199254740992", 1), 200, 4},
		{"wrong path", rename, path, strings.Replace(valid, `["New"]`, `["Old"]`, 1), 200, 4},
		{"valid environment path", env, envPath, envReceipt, 200, 0},
		{"null project path segment", env, envPath, strings.Replace(envReceipt, `"  Projet/東京  "`, `null`, 1), 200, 4},
		{"empty project path segment", env, envPath, strings.Replace(envReceipt, `"  Projet/東京  "`, `""`, 1), 200, 4},
		{"NUL project path segment", env, envPath, strings.Replace(envReceipt, `"  Projet/東京  "`, `"p\u0000"`, 1), 200, 4},
		{"unpaired surrogate in project name", env, envPath, strings.Replace(envReceipt, `"  Projet/東京  "`, `"p\ud800"`, 1), 200, 4},
		{"invalid UTF-8 in project name", env, envPath, strings.Replace(envReceipt, `"  Projet/東京  "`, "\"p\xff\"", 1), 200, 4},
		{"valid Unicode escapes in project name", env, envPath, strings.Replace(envReceipt, `"  Projet/東京  "`, `"p\ud834\udd1e\ufffd\\ud800"`, 1), 200, 0},
		{"invalid retained slug", rename, path, strings.Replace(valid, `"slug":"old"`, `"slug":"/old"`, 1), 200, 4},
		{"wrong create slug", []string{"create-project", "New"}, "/api/v1/projects", strings.Replace(valid, `"changed":true`, `"created":true`, 1), 200, 4},
		{"duplicate flag", rename, path, strings.Replace(valid, `"changed":true`, `"changed":false,"changed":true`, 1), 200, 4},
		{"wrong revision", rename, path, strings.Replace(valid, next, rev, 1), 200, 4},
		{"trailing response", rename, path, valid + `{"message":"fixture-canary"}`, 200, 4},
		{"redirect refused", rename, path, "fixture-canary", 307, 4},
		{"proxy error", rename, path, "fixture-canary", 502, 4},
		{"lost response after submission", rename, path, "", -1, 4},
		{"bare refusal", rename, path, "fixture-canary", 409, 3},
		{"read diagnostic", []string{"workspace"}, "/api/v1/workspace", `{"code":"fixture-canary","message":"fixture-canary"}`, 403, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.RequestURI() != tc.path {
					t.Error("unexpected target")
				}
				if tc.args[0] == "rename-project" {
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Contains(body, []byte(rev)) {
						t.Error("missing exact revision in request")
					}
				}
				if tc.status < 0 {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				w.Header().Set("Location", "/fixture-canary")
				if tc.status == 0 {
					w.WriteHeader(500)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer s.Close()
			cmd := exec.CommandContext(t.Context(), filepath.Join(dir, "krill-cli"), append([]string{"--json"}, tc.args...)...)
			cmd.Dir = dir
			cmd.Env = []string{"HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "KRILL_TOKEN=synthetic", "KRILL_SERVER=" + s.URL}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit {
				t.Errorf("want exit %d, got %v", tc.exit, err)
			}
			if strings.Contains(stdout.String()+stderr.String(), "fixture-canary") {
				t.Error("CLI reflected diagnostic content")
			}
			if tc.exit == 0 && (stdout.Len() == 0 || stderr.Len() != 0) || tc.exit != 0 && (stdout.Len() != 0 || stderr.Len() == 0) {
				t.Error("invalid stdout/stderr separation")
			}
			if tc.name == "large ID" && !strings.Contains(stdout.String(), id) {
				t.Error("CLI rounded ID")
			}
			if tc.name == "valid environment path" && !strings.Contains(stdout.String(), `"  Projet/東京  "`) {
				t.Error("CLI did not preserve the project name in the path")
			}
			if tc.exit == 4 && !strings.Contains(stderr.String(), "outcome unknown") {
				t.Error("missing outcome-unknown diagnostic")
			}
			want := int32(1)
			if tc.path == "" {
				want = 0
			}
			if calls.Load() != want {
				t.Errorf("made %d requests, want %d", calls.Load(), want)
			}
		})
	}
}
