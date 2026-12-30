package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"golang.org/x/sys/unix"
)

func TestAutoDeployProtectedCLIOnPTY(t *testing.T) {
	home := t.TempDir()
	bin := os.Getenv("KRILL_AUTODEPLOY_TEST_BIN")
	if bin == "" {
		buildCLI(t, home)
		bin = filepath.Join(home, "krill-cli")
	}
	t.Setenv(cliconfig.EnvHome, home)
	value, previous, next := strings.Repeat("5e", 32), strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, terminal           string
		status, expected, writes int
	}{
		{"protect input", "send", 200, 0, 1},
		{"do not follow redirects", "send", 307, 4, 1},
		{"do not retry ambiguous server errors", "send", 503, 4, 1},
		{"interrupted before send", "interrupt", 200, 3, 0},
		{"refuse redirected stdout", "redirect", 200, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, reads atomic.Int32
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/apps/13/autodeploy":
					reads.Add(1)
					fmt.Fprintf(w, `{"app_id":13,"kind":"ci_deploy_hook","enabled":false,"credential_configured":true,"revision":%q}`, previous)
				case r.Method == http.MethodPut && r.URL.Path == "/api/v1/apps/13/autodeploy-secret":
					writes.Add(1)
					var body map[string]any
					if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 5 || body["secret"] != value || body["confirm"] != true || body["secure_channel_ready"] != true || body["kind"] != "ci_deploy_hook" || body["expected_revision"] != previous {
						t.Error("did not submit the exact confirmed protected request")
					}
					if tc.status != http.StatusOK {
						w.Header().Set("Location", "/reflected-marker")
						w.Header().Set("X-Request-ID", value)
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, value)
						return
					}
					fmt.Fprintf(w, `{"app_id":13,"kind":"ci_deploy_hook","enabled":false,"credential_configured":true,"changed":true,"revision":%q}`, next)
				default:
					t.Error("made an unexpected request")
					http.NotFound(w, r)
				}
			}))
			defer s.Close()
			ca := linkTLSRoot(t, s)
			if err := cliconfig.Save(&cliconfig.Store{Current: "op", Contexts: map[string]cliconfig.Context{"op": {Server: s.URL, Token: "synthetic"}}}); err != nil {
				t.Fatal(err)
			}
			exit, out := autoDeployTestPTY(t, bin, home, ca, tc.terminal, value)
			if strings.Contains(out, value) || strings.Contains(out, "reflected-marker") {
				t.Fatal("credential or untrusted response was reflected")
			}
			if exit != tc.expected || writes.Load() != int32(tc.writes) || (tc.terminal == "redirect" && reads.Load() != 0) {
				t.Fatalf("unexpected exit %d, reads %d, writes %d; want exit %d and %d writes", exit, reads.Load(), writes.Load(), tc.expected, tc.writes)
			}
			if tc.expected == 4 && !strings.Contains(out, "outcome unknown") {
				t.Fatal("missing safe outcome-unknown diagnostic")
			}
		})
	}
}

func autoDeployTestPTY(t *testing.T, bin, home, ca, mode, value string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	num, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile("/dev/pts/"+i64(int64(num)), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	cmd := exec.CommandContext(ctx, bin, "--context", "op", "set-autodeploy-secret", "13")
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, cliconfig.EnvHome + "=" + home, "SSL_CERT_FILE=" + ca}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	var redirected bytes.Buffer
	if mode == "redirect" {
		cmd.Stdout = &redirected
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = slave.Close()
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	var captured bytes.Buffer
	var approved, submitted bool
	var buf [1024]byte
	for {
		n, err := master.Read(buf[:])
		captured.Write(buf[:n])
		if !approved && bytes.Contains(captured.Bytes(), []byte("Type confirm when")) {
			approved = true
			if _, err := io.WriteString(master, "confirm\n"); err != nil {
				t.Fatal(err)
			}
		}
		if !submitted && bytes.Contains(captured.Bytes(), []byte("New webhook credential: ")) {
			submitted = true
			if mode == "interrupt" {
				if err := cmd.Process.Signal(os.Interrupt); err != nil {
					t.Fatal(err)
				}
			} else if _, err := io.WriteString(master, value+"\n"); err != nil {
				t.Fatal(err)
			}
		}
		if err != nil {
			break
		}
	}
	wait := cmd.Wait()
	if ctx.Err() != nil || cmd.ProcessState == nil {
		t.Fatalf("CLI did not exit: %v", wait)
	}
	return cmd.ProcessState.ExitCode(), captured.String() + redirected.String()
}
