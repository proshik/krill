package cli

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/proshik/krill/internal/krillcli/cliconfig"
)

func TestStateBackupTargetTTY(t *testing.T) {
	const access, pass = "fixture-access-tty-86", "fixture-secret-tty-86"
	var applications, intercepted atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { intercepted.Add(1); w.WriteHeader(http.StatusBadGateway) }))
	defer trap.Close()
	type reply struct {
		status        int
		body, preview string
	}
	var response atomic.Pointer[reply]
	h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-operator" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/state-backup":
			_, _ = w.Write([]byte(`{"revision":"fixture-revision"}`))
		case "PUT /api/v1/state-backup/settings":
			var in struct {
				Target struct{ Retention int }
			}
			var args struct{ Target json.RawMessage }
			if json.NewDecoder(r.Body).Decode(&args) != nil || json.Unmarshal(args.Target, &in.Target) != nil || in.Target.Retention != 10 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if fixture := response.Load().preview; fixture != "" {
				_, _ = w.Write([]byte(fixture))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "preview", "preview": map[string]any{"confirmation": "fixture-confirm", "target": args.Target, "requires_credentials": true}})
		case "PUT /api/v1/state-backup/target":
			applications.Add(1)
			var in struct {
				Access       string `json:"access_key"`
				Secret       string `json:"secret_key"`
				Confirmation string `json:"confirmation"`
				Revision     string `json:"expected_revision"`
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Access != access || in.Secret != pass || in.Confirmation != "fixture-confirm" || in.Revision != "fixture-revision" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rep := response.Load()
			w.Header().Set("Location", trap.URL)
			w.WriteHeader(rep.status)
			_, _ = w.Write([]byte(rep.body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer h.Close()
	dir := t.TempDir()
	t.Setenv(cliconfig.EnvHome, dir)
	store := &cliconfig.Store{Version: 1, Current: "fixture", Contexts: map[string]cliconfig.Context{"fixture": {Server: h.URL, Token: "fixture-operator"}}}
	if err := cliconfig.Save(store); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		exit  int
		reply reply
	}{
		{"verified TLS", 0, reply{status: 200, body: `{"status":"saved"}`}},
		{"do not follow 307", 4, reply{status: 307, body: "response-canary"}},
		{"request timeout", 4, reply{status: 408, body: "response-canary"}},
		{"connection closed", 4, reply{status: 499, body: "response-canary"}},
		{"gateway error", 4, reply{status: 503, body: "response-canary"}},
		{"trailing apply response", 4, reply{status: 200, body: `{"status":"saved"}{}`}},
		{"duplicate apply response", 4, reply{status: 200, body: `{"status":"response-canary","status":"saved"}`}},
		{"incomplete preview", 4, reply{preview: `{"status":"preview","preview":{"confirmation":"response-canary","target":{}}}`}},
		{"duplicate preview", 4, reply{preview: `{"status":"preview","preview":{"confirmation":"response-canary","confirmation":"fixture-confirm","target":{},"requires_credentials":true}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response.Store(&tc.reply)
			before := applications.Load()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			driver := exec.CommandContext(ctx, "python3", "-I", "-c", stateBackupTTYDriver, bin)
			if tc.reply.preview != "" {
				driver.Args = append(driver.Args, "no-prompts")
			}
			driver.Stdin = strings.NewReader(access + "\n" + pass + "\n")
			for _, e := range os.Environ() {
				k, _, _ := strings.Cut(e, "=")
				if k != cliconfig.EnvToken && k != cliconfig.EnvServer && k != cliconfig.EnvContext {
					driver.Env = append(driver.Env, e)
				}
			}
			driver.Env = append(driver.Env, "KRILL_SBK_HELPER_CA="+cert, "GODEBUG=x509usefallbackroots=1", "HTTPS_PROXY="+trap.URL)
			out, err := driver.CombinedOutput()
			var exit *exec.ExitError
			if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != tc.exit) || err == nil && tc.exit != 0 {
				t.Fatalf("unexpected terminal result: %v (%s)", err, strings.TrimSpace(string(out)))
			}
			var want int32
			if tc.reply.preview == "" {
				want = 1
			}
			if applications.Load()-before != want || intercepted.Load() != 0 {
				t.Fatalf("unexpected request counts: apply=%d proxy/redirect=%d", applications.Load()-before, intercepted.Load())
			}
		})
	}
}

func TestStateBackupTargetTTYProcess(t *testing.T) {
	file := os.Getenv("KRILL_SBK_HELPER_CA")
	if file == "" {
		return
	}
	cert, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("invalid synthetic test certificate")
	}
	x509.SetFallbackRoots(roots)
	os.Args = []string{"krill-cli", "--context", "fixture", "state-backup", "target", "--bucket", "fixture-bucket", "--recipient", "age1fixture", "--retention", "010"}
	os.Exit(Execute("test-fixture"))
}

const stateBackupTTYDriver = `
import os, pty, select, signal, sys, termios, time
access, secret = sys.stdin.buffer.read().splitlines()
pid, fd = pty.fork()
if pid == 0:
    os.execv(sys.argv[1], [sys.argv[1], '-test.run=^TestStateBackupTargetTTYProcess$'])
status = None
try:
    prompts = [] if len(sys.argv) > 2 else [(b'Type confirm to continue:', b'confirm'), (b'New S3 access key:', access), (b'New S3 secret key:', secret)]
    sent, transcript = 0, b''
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        if select.select([fd], [], [], 0.1)[0]:
            try: chunk = os.read(fd, 4096)
            except OSError: break
            if not chunk: break
            transcript += chunk
            if sent < len(prompts) and prompts[sent][0] in transcript:
                if termios.tcgetattr(fd)[3] & termios.ECHO: sys.exit(120)
                os.write(fd, prompts[sent][1] + b'\n')
                sent += 1
        ready, s = os.waitpid(pid, os.WNOHANG)
        if ready: status = s; break
    # The PTY can close before the child becomes waitable.
    while status is None:
        ready, s = os.waitpid(pid, os.WNOHANG)
        if ready: status = s; break
        remaining = deadline - time.monotonic()
        if remaining <= 0: break
        time.sleep(min(0.01, remaining))
    if status is None or sent != len(prompts) or access in transcript or secret in transcript:
        sys.stderr.buffer.write(transcript.replace(access,b'[redacted]').replace(secret,b'[redacted]'))
        sys.exit(121)
    if b'response-canary' in transcript or (not prompts and b'Type confirm to continue:' in transcript): sys.exit(123)
    if not termios.tcgetattr(fd)[3] & termios.ECHO: sys.exit(122)
    sys.exit(os.waitstatus_to_exitcode(status))
finally:
    if status is None:
        os.kill(pid, signal.SIGKILL)
        os.waitpid(pid, 0)
    os.close(fd)
`
