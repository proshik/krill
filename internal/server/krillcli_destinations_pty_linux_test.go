package server_test

import (
	"bytes"
	"context"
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
	"syscall"
	"testing"
	"time"

	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"golang.org/x/sys/unix"
)

func TestKrillCLIDestinationsProtectedPTY(t *testing.T) {
	bin := linkControlsBinary(t)
	for _, tc := range []struct {
		name   string
		status int
		exit   int
		sends  bool
	}{
		{"success", 200, 0, true}, {"redirect", 307, 4, true}, {"timeout", 408, 4, true}, {"closed", 499, 4, true}, {"proxy", 503, 4, true}, {"wrong-receipt", 200, 4, true}, {"eof", 200, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var applied, redirected atomic.Int32
			tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/whoami":
					io.WriteString(w, `{"user_id":1,"org_id":9,"org_name":"Fixture","level":"operator","role":"owner","can_write":true}`)
				case "/api/v1/backup-destinations/preview":
					var payload map[string]string
					if json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 4 || payload["name"] != "fixture" || payload["bucket"] != "fixture-bucket" {
						t.Error("unexpected preview body")
					}
					io.WriteString(w, `{"org_id":9,"name":"fixture","endpoint":"","bucket":"fixture-bucket","region":"us-east-1","confirmation":"ABCDEFGHIJKLMNOPQRSTUVWXYZ"}`)
				case "/api/v1/backup-destinations":
					applied.Add(1)
					var payload map[string]string
					if json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 7 || payload["access_key"] != destinationAccessMarker || payload["secret_key"] != destinationSecretMarker || payload["confirmation"] != "ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
						t.Error("protected apply did not receive the exact confirmed pair")
					}
					if tc.status == 307 {
						w.Header().Set("Location", "/redirected/"+destinationSecretMarker)
					}
					w.WriteHeader(tc.status)
					if tc.status == 200 {
						resultOrg := "9"
						if tc.name == "wrong-receipt" {
							resultOrg = "10"
						}
						io.WriteString(w, `{"id":17,"org_id":`+resultOrg+`,"name":"fixture","endpoint":"","bucket":"fixture-bucket","region":"us-east-1","created":true}`)
					} else {
						io.WriteString(w, destinationAccessMarker+destinationSecretMarker)
					}
				default:
					redirected.Add(1)
					w.WriteHeader(404)
				}
			}))
			defer tls.Close()
			home := linkControlsHome(t, map[string]cliconfig.Context{"fixture": {Server: tls.URL, Token: "fixture-pat"}})
			ca := filepath.Join(home, "fixture-ca.pem")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tls.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			status, out := runDestinationPTY(t, bin, home, ca, tc.sends)
			if status != tc.exit {
				t.Fatalf("protected command exit %d, want %d", status, tc.exit)
			}
			if strings.Contains(out, destinationAccessMarker) || strings.Contains(out, destinationSecretMarker) {
				t.Fatal("protected terminal echoed credentials or a raw response")
			}
			if tc.sends && applied.Load() != 1 || !tc.sends && applied.Load() != 0 || redirected.Load() != 0 {
				t.Fatalf("unexpected submission/redirect counts: %d/%d", applied.Load(), redirected.Load())
			}
			if tc.exit == 4 && !strings.Contains(out, "reread the unique name and ID") {
				t.Fatal("unknown outcome did not advise rereading")
			}
		})
	}
}

func runDestinationPTY(t *testing.T, bin, home, ca string, submit bool) (int, string) {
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
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile("/dev/pts/"+i64(int64(n)), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, bin, "--context", "fixture", "backups", "destinations", "create", "--name", "fixture", "--bucket", "fixture-bucket")
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, cliconfig.EnvHome + "=" + home, "SSL_CERT_FILE=" + ca}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	err = cmd.Start()
	_ = slave.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	prompts := []string{"Type confirm to continue: ", "S3 access key: ", "S3 secret key: "}
	input := []string{"confirm\n", destinationAccessMarker + "\n", destinationSecretMarker + "\n"}
	if !submit {
		input[2] = "\x04"
	}
	var out bytes.Buffer
	var b [1024]byte
	i := 0
	for {
		count, err := master.Read(b[:])
		out.Write(b[:count])
		if i < len(prompts) && bytes.Contains(out.Bytes(), []byte(prompts[i])) {
			if _, writeErr := io.WriteString(master, input[i]); writeErr != nil && !errors.Is(writeErr, syscall.EIO) {
				t.Fatal("could not answer protected prompt")
			}
			i++
		}
		if err != nil {
			break
		}
	}
	_ = cmd.Wait()
	if ctx.Err() != nil || cmd.ProcessState == nil {
		t.Fatal("protected terminal did not terminate")
	}
	return cmd.ProcessState.ExitCode(), out.String()
}
