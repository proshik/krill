package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"github.com/proshik/krill/internal/link"
)

type linkFixtureLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *linkFixtureLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

func (l *linkFixtureLog) contains(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Contains(l.buf.Bytes(), []byte(s))
}

var linkConfirmation = regexp.MustCompile(`Type ([A-Z2-7]{8}) to confirm: `)

func linkCLIOnPTY(t *testing.T, bin, home, ca string, reply func(string) bool, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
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
	cmd := exec.CommandContext(ctx, bin, args...)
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
		cancel()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	}()
	var out bytes.Buffer
	var responded bool
	var buf [1024]byte
	for {
		n, err := master.Read(buf[:])
		out.Write(buf[:n])
		if m := linkConfirmation.FindSubmatch(out.Bytes()); !responded && m != nil {
			responded = true
			answer := "cancel"
			if reply != nil && reply(out.String()) {
				answer = string(m[1])
			}
			if _, err := io.WriteString(master, answer+"\n"); err != nil && !errors.Is(err, syscall.EIO) {
				t.Error("could not answer Link PTY prompt")
				break
			}
		}
		if err != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil || cmd.ProcessState == nil {
		t.Fatalf("CLI PTY did not exit: %v", waitErr)
	}
	return cmd.ProcessState.ExitCode(), out.String()
}

func linkPort443(t *testing.T, gateway string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:443")
	if err != nil {
		t.Fatalf("isolated Link gateway :443: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	workers.Go(func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			workers.Go(func() {
				defer down.Close()
				up, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", gateway)
				if err != nil {
					return
				}
				defer up.Close()
				stop := context.AfterFunc(ctx, func() { _ = up.Close(); _ = down.Close() })
				defer stop()
				done := make(chan struct{})
				go func() { _, _ = io.Copy(up, down); _ = up.Close(); close(done) }()
				_, _ = io.Copy(down, up)
				_ = down.Close()
				<-done
			})
		}
	})
	t.Cleanup(func() { cancel(); _ = ln.Close(); workers.Wait() })
}

func linkTLSRoot(t *testing.T, s *httptest.Server) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture-ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestKrillCLILinkPairIsolated443(t *testing.T) {
	if os.Getenv("KRL102_TEST_LINK_443") != "1" {
		t.Skip("set KRL102_TEST_LINK_443=1 only in a disposable Linux network namespace with relay.example.test mapped to 127.0.0.1")
	}
	const publicHost = "relay.example.test"
	addrs, err := net.DefaultResolver.LookupIPAddr(t.Context(), publicHost)
	if err != nil || len(addrs) != 1 || !addrs[0].IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatal("isolated relay DNS prerequisite is not met")
	}
	var logs linkFixtureLog
	oldLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLog) })
	bin := linkControlsBinary(t)
	relay := newLinkServer(t, "198.51.100.10", withLinkAPI)
	rToken, rOrg := linkOperatorToken(t, relay, "relay@example.test")
	if err := relay.link.SetRelay(t.Context(), publicHost); err != nil {
		t.Fatal(err)
	}
	linkPort443(t, localLinkAPIGateway(t, relay))

	for _, tc := range []struct {
		name string
		drop string
		exit int
	}{{"success", "", 0}, {"issue-lost", "issue", 4}, {"client-save-failed", "", 4}, {"redeem-lost", "redeem", 4}} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newLinkServer(t, "198.51.100.20", withLinkAPI)
			if err := peer.link.SetClient(t.Context()); err != nil {
				t.Fatal(err)
			}
			cToken, cOrg := linkOperatorToken(t, peer, "client@example.test")
			if tc.name == "client-save-failed" {
				if _, err := peer.pool.Exec(t.Context(), `CREATE FUNCTION refuse_fixture_pair_save() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN RAISE EXCEPTION 'fixture rejects pair save'; END $$;
					CREATE TRIGGER refuse_fixture_pair_save BEFORE UPDATE ON link_settings
					FOR EACH ROW WHEN (OLD.paired_at IS NULL AND NEW.paired_at IS NOT NULL) EXECUTE FUNCTION refuse_fixture_pair_save()`); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			var issue, redeem, otherWrites int
			var syntheticCode string
			wrap := func(e *linkEnv, phase string) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						e.h.ServeHTTP(w, r)
						return
					}
					mu.Lock()
					defer mu.Unlock()
					switch r.URL.Path {
					case "/api/v1/link/pairing-codes":
						issue++
					case "/api/v1/link/pair":
						redeem++
					default:
						otherWrites++
					}
					rec := httptest.NewRecorder()
					e.h.ServeHTTP(rec, r)
					if phase == "issue" && rec.Code == 200 {
						var response struct{ Code string }
						if json.Unmarshal(rec.Body.Bytes(), &response) != nil {
							t.Error("fixture could not decode the issued invitation")
						}
						syntheticCode = response.Code
					}
					if tc.drop == phase {
						conn, _, err := http.NewResponseController(w).Hijack()
						if err == nil {
							_ = conn.Close()
						} else {
							t.Error("could not drop the fixture response")
						}
						return
					}
					maps.Copy(w.Header(), rec.Header())
					w.WriteHeader(rec.Code)
					_, _ = w.Write(rec.Body.Bytes())
				}
			}
			rAPI := httptest.NewTLSServer(wrap(relay, "issue"))
			defer rAPI.Close()
			cAPI := httptest.NewTLSServer(wrap(peer, "redeem"))
			defer cAPI.Close()
			ca := linkTLSRoot(t, rAPI)
			home := linkControlsHome(t, map[string]cliconfig.Context{"relay": {Server: rAPI.URL, Token: rToken}, "client": {Server: cAPI.URL, Token: cToken}})
			approve := func(preview string) bool {
				return strings.Contains(preview, rAPI.URL) && strings.Contains(preview, cAPI.URL) && strings.Contains(preview, publicHost+":443")
			}
			args := []string{"link", "pair", "--relay-context", "relay", "--client-context", "client", "--peer-name", tc.name}
			if tc.name == "success" {
				// Neither a local refusal nor an untrusted server may issue anything.
				if exit, _ := linkCLIOnPTY(t, bin, home, ca, nil, args...); exit == 0 {
					t.Fatal("unconfirmed pair succeeded")
				}
				if exit, _ := linkCLIOnPTY(t, bin, home, "/nonexistent", approve, args...); exit == 0 {
					t.Fatal("untrusted TLS was accepted")
				}
				for _, side := range []struct {
					e     *linkEnv
					email string
					org   int64
				}{{relay, "relay@example.test", rOrg}, {peer, "client@example.test", cOrg}} {
					user, err := side.e.q.GetUserByEmail(t.Context(), side.email)
					if err != nil {
						t.Fatal(err)
					}
					member, err := side.e.q.GetMembership(t.Context(), db.GetMembershipParams{UserID: user.ID, OrganizationID: side.org})
					if err != nil {
						t.Fatal(err)
					}
					for _, instance := range []bool{false, true} {
						seenPrompt := false
						exit, _ := linkCLIOnPTY(t, bin, home, ca, func(preview string) bool {
							seenPrompt = true
							if instance {
								err = side.e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: user.ID, IsAdmin: false})
							} else {
								err = side.e.q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: "member"})
							}
							if err != nil {
								t.Error("could not demote fixture operator")
								return false
							}
							return approve(preview)
						}, args...)
						if !seenPrompt || exit != 6 {
							t.Error("demotion after confirmation preview did not refuse issuance")
						}
						if err := side.e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: user.ID, IsAdmin: true}); err != nil {
							t.Fatal(err)
						}
						if !instance {
							if err := side.e.q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: "owner"}); err != nil {
								t.Fatal(err)
							}
							oldToken := cToken
							if side.e == relay {
								oldToken = rToken
							}
							assertRoleRevokedPAT(t, side.e, oldToken, nil)
							fresh := issueAPIToken(t, side.e.q, user.ID, side.org, api.LevelOperator)
							if side.e == relay {
								rToken = fresh
							} else {
								cToken = fresh
							}
							home = linkControlsHome(t, map[string]cliconfig.Context{"relay": {Server: rAPI.URL, Token: rToken}, "client": {Server: cAPI.URL, Token: cToken}})
						}
					}
				}
				mu.Lock()
				if issue+redeem+otherWrites != 0 {
					t.Error("refusal issued a write")
				}
				mu.Unlock()
			}
			exit, output := linkCLIOnPTY(t, bin, home, ca, approve, args...)
			row, err := peer.link.Settings(t.Context())
			wantRedeemed := tc.drop != "issue"
			wantPaired := wantRedeemed && tc.name != "client-save-failed"
			if err != nil || row.PairedAt.Valid != wantPaired {
				t.Fatal("unexpected persisted client pairing state")
			}
			if wantPaired && (row.RelayAddr == nil || *row.RelayAddr != publicHost+":443") {
				t.Fatal("client did not persist the original :443 address")
			}
			if exit != tc.exit {
				t.Errorf("pair exit %d, want %d; preview=%t, outcome=%t", exit, tc.exit, approve(output), strings.Contains(output, "outcome unknown"))
			}
			if tc.exit != 0 && (!strings.Contains(output, "No retry or cleanup") || !strings.Contains(output, "Relay:") || !strings.Contains(output, "Client:")) {
				t.Error("uncertain result did not report both observations")
			}
			if tc.name == "success" {
				args[len(args)-1] = "must-not-issue"
				if exit, _ := linkCLIOnPTY(t, bin, home, ca, approve, args...); exit != 3 {
					t.Error("existing client pair was not rejected before issuance")
				}
			}
			defer func() {
				if tc.name != "success" {
					return
				}
				allow := func(string) bool { return true }
				if exit, _ := linkCLIOnPTY(t, bin, home, ca, allow, "--context", "relay", "link", "remove-peer", tc.name); exit != 0 {
					t.Error("explicit peer removal failed")
				}
				if count, err := relay.q.CountLinkPeersByName(t.Context(), tc.name); err != nil || count != 0 {
					t.Error("explicit removal did not revoke the relay peer")
				}
				stored, err := peer.link.Settings(t.Context())
				if err != nil || !stored.PairedAt.Valid {
					t.Error("peer removal unexpectedly erased the client pair")
				}
				if exit, _ := linkCLIOnPTY(t, bin, home, ca, allow, "--context", "client", "link", "unpair"); exit != 0 {
					t.Error("explicit client unpair failed")
				}
				stored, err = peer.link.Settings(t.Context())
				if err != nil || stored.PairedAt.Valid {
					t.Error("explicit client unpair did not clear the local pair")
				}
			}()
			mu.Lock()
			defer mu.Unlock()
			wantRedeem := 0
			if wantRedeemed {
				wantRedeem = 1
			}
			var persisted int
			if err := relay.pool.QueryRow(t.Context(), "SELECT count(*) FROM link_peers WHERE name=$1", tc.name).Scan(&persisted); err != nil || persisted != wantRedeem {
				t.Error("relay no longer reflects the completed redemption")
			}
			if issue != 1 || redeem != wantRedeem || otherWrites != 0 {
				t.Errorf("issuance=%d redemption=%d other writes=%d", issue, redeem, otherWrites)
			}
			code, err := link.DecodeCode(syntheticCode)
			if err != nil || code.Addr != publicHost+":443" || strings.Contains(output, syntheticCode) || strings.Contains(output, code.Secret) || logs.contains(syntheticCode) || logs.contains(code.Secret) {
				t.Error("invitation leaked or did not use its original :443 endpoint")
			}
			if err := filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				b, err := os.ReadFile(path)
				if err == nil && syntheticCode != "" && (bytes.Contains(b, []byte(syntheticCode)) || bytes.Contains(b, []byte(code.Secret))) {
					t.Error("fixture invitation leaked to a local file")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
