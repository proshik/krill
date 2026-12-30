package cli

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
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

	"github.com/proshik/krill/internal/krillcli/cliconfig"
)

const ttyChat = "-818382771999"
const ttyBot = "82952:tty-synthetic-marker"
const ttyOp = "0123456789abcdef0123456789abcdef"

func TestNotificationsTLSAndPersonalTTY(t *testing.T) {
	var prepared, committed, reached atomic.Int32
	var mode atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Add(1); w.WriteHeader(500) }))
	defer trap.Close()
	h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-operator" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/notifications":
			io.WriteString(w, `{"revision":7,"configured":true,"enabled":true,"notify_deploy":true,"notify_deploy_success":false,"notify_backup":true,"notify_health":true,"lang":"en","digest_enabled":false,"digest_time":"11:00","digest_tz":"UTC"}`)
		case "POST /api/v1/notifications/prepare":
			prepared.Add(1)
			var in struct {
				Kind     string
				Revision int64
				Chat     string `json:"chat_id"`
				Bot      string `json:"bot_token"`
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Revision != 7 || in.Chat != ttyChat ||
				(in.Kind != "test" && in.Kind != "pair") || (in.Kind == "pair" && in.Bot != ttyBot) || (in.Kind == "test" && in.Bot != "") {
				w.WriteHeader(400)
				return
			}
			if in.Kind == "pair" {
				io.WriteString(w, `{"id":"`+ttyOp+`","kind":"pair","revision":7,"parts":[]}`)
				return
			}
			io.WriteString(w, `{"id":"`+ttyOp+`","kind":"test","revision":7,"parts":["fixture exact delivery text"]}`)
		case "POST /api/v1/notifications/confirm":
			committed.Add(1)
			var in struct {
				ID, Kind string
				Revision int64
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.ID != ttyOp || (in.Kind != "test" && in.Kind != "pair") || in.Revision != 7 {
				w.WriteHeader(400)
				return
			}
			if in.Kind == "pair" {
				io.WriteString(w, `{"id":"`+ttyOp+`","kind":"pair","revision":7,"parts":0,"accepted":0,"state":"saved"}`)
				return
			}
			if status := mode.Load(); status > 0 {
				w.Header().Set("Location", trap.URL+"/leaky-location-marker")
				w.WriteHeader(int(status))
				io.WriteString(w, "leaky-error-marker")
				return
			}
			if mode.Load() < 0 {
				io.WriteString(w, `{"id":"`+ttyOp+`","kind":"test","revision":7,"parts":1,"accepted":1,"state":"leaky-error-marker","state":"sent"}`)
				return
			}
			io.WriteString(w, `{"id":"`+ttyOp+`","kind":"test","revision":7,"parts":1,"accepted":1,"state":"sent"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer h.Close()
	dir := t.TempDir()
	t.Setenv(cliconfig.EnvHome, dir)
	store := &cliconfig.Store{Version: 1, Current: "fixture", Contexts: map[string]cliconfig.Context{"fixture": {Server: h.URL, Token: "synthetic-operator"}}}
	if err := cliconfig.Save(store); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, behavior string
		status         int32
		exit           int
		wantsCommit    bool
	}{
		{"verified", "confirm", 0, 0, true}, {"redirect", "confirm", 307, 4, true}, {"timeout", "confirm", 408, 4, true}, {"closed", "confirm", 499, 4, true}, {"server-error", "confirm", 503, 4, true}, {"duplicate receipt", "confirm", -1, 4, true},
		{"interrupt", "cancel", 0, 3, false}, {"preview", "preview", 0, 0, false}, {"rotate privately", "pair", 0, 0, true}, {"EOF before prepare", "eof", 0, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforePrepare, before := prepared.Load(), committed.Load()
			mode.Store(tc.status)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "python3", "-I", "-c", notificationsTTYDriver, bin, tc.behavior)
			for _, kv := range os.Environ() {
				key, _, _ := strings.Cut(kv, "=")
				switch key {
				case cliconfig.EnvToken, cliconfig.EnvServer, cliconfig.EnvContext, "HOME", "GODEBUG", "HTTPS_PROXY":
				default:
					cmd.Env = append(cmd.Env, kv)
				}
			}
			cmd.Env = append(cmd.Env, "HOME="+dir, "KRILL_NOTIF_TEST_CA="+ca, "GODEBUG=x509usefallbackroots=1", "HTTPS_PROXY="+trap.URL)
			cmd.Stdin = strings.NewReader(ttyChat + "\n" + ttyBot + "\n")
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if (err == nil && tc.exit != 0) || (err != nil && (!errors.As(err, &exit) || exit.ExitCode() != tc.exit)) {
				t.Fatalf("PTY phase failed: %v (%s)", err, out)
			}
			var count int32
			if tc.wantsCommit {
				count = 1
			}
			var wantPrepare int32 = 1
			if tc.behavior == "eof" {
				wantPrepare = 0
			}
			if prepared.Load()-beforePrepare != wantPrepare || committed.Load()-before != count || reached.Load() != 0 {
				t.Fatal("unexpected prepare, commit, or redirected request")
			}
		})
	}
}

func TestNotificationsTTYProcess(t *testing.T) {
	ca := os.Getenv("KRILL_NOTIF_TEST_CA")
	if ca == "" {
		return
	}
	data, err := os.ReadFile(ca)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data) {
		t.Fatal("invalid synthetic TLS root")
	}
	x509.SetFallbackRoots(roots)
	os.Args = []string{"krill-cli", "--context", "fixture", "notifications", "test"}
	if os.Getenv("KRILL_NOTIF_TEST_PAIR") == "1" {
		os.Args[len(os.Args)-1] = "pair"
	}
	if os.Getenv("KRILL_NOTIF_TEST_PREVIEW") == "1" {
		os.Args = append(os.Args, "--preview-only")
	}
	os.Exit(Execute("test-fixture"))
}

const notificationsTTYDriver = `
import os, pty, select, signal, sys, termios, time
chat, bot = sys.stdin.buffer.read().splitlines()
mode = sys.argv[2]
if mode == 'pair': os.environ['KRILL_NOTIF_TEST_PAIR'] = '1'
if mode == 'preview': os.environ['KRILL_NOTIF_TEST_PREVIEW'] = '1'
pid, fd = pty.fork()
if pid == 0:
    os.execv(sys.argv[1],[sys.argv[1],'-test.run=^TestNotificationsTTYProcess$'])
output = b''
phase = 0
status = None
try:
    end = time.monotonic() + 10
    while time.monotonic() < end:
        if select.select([fd], [], [], .1)[0]:
            try: part = os.read(fd, 4096)
            except OSError: break
            if not part: break
            output += part
        if phase == 0 and b'Enter the exact chat ID' in output:
            assert not termios.tcgetattr(fd)[3] & termios.ECHO
            os.write(fd,b'\x04' if mode == 'eof' else chat+b'\n')
            phase = 1
        if phase == 1 and mode == 'pair' and b'Enter bot token' in output:
            assert not termios.tcgetattr(fd)[3] & termios.ECHO
            os.write(fd,bot+b'\n')
            phase = 3
        if phase in (1,3) and b'Type confirm to proceed:' in output:
            assert b'fixture exact delivery text' in output or (mode == 'pair' and b'exact pair you entered' in output)
            assert not termios.tcgetattr(fd)[3] & termios.ECHO
            if mode == 'cancel': os.kill(pid,signal.SIGINT)
            else: os.write(fd,b'confirm\n')
            phase = 2
    assert chat not in output and bot not in output and b'leaky-error-marker' not in output and b'leaky-location-marker' not in output
    if mode not in ('eof','pair'): assert b'fixture exact delivery text' in output
    assert phase == (1 if mode in ('preview','eof') else 2)
    _,status = os.waitpid(pid,0)
    sys.exit(os.waitstatus_to_exitcode(status))
finally:
    if status is None:
        try: os.kill(pid,signal.SIGKILL)
        except ProcessLookupError: pass
        os.waitpid(pid,0)
    os.close(fd)
`
