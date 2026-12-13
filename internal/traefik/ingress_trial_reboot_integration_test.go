//go:build integration

package traefik

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/docker"
)

const (
	rebootIP     = "10.77.88.1"
	rebootAddr   = rebootIP + ":443"
	rebootURL    = "http://" + rebootIP + ":18089"
	rebootRoot   = "/var/lib/krl5-reboot"
	rebootPlugin = "/opt/krl5-reboot/plugins"
	rebootSocket = "unix:///var/run/docker.sock"
	rebootState  = "fixture-acme-state\n"
)

type rebootCase struct {
	Network, BootID, Token, GuardKey, Generation string
	LegacyJSON, CandidateJSON                    json.RawMessage
}

func TestIngressGatewayRebootFixture(t *testing.T) {
	if os.Getenv("KRILL_REBOOT_FIXTURE") != "krl5-reboot-vz" || len(os.Args) < 2 || os.Args[len(os.Args)-2] != "--" {
		t.Skip("run in the isolated reboot guest")
	}
	ctx := t.Context()
	owner := rebootRead(t, "/etc/krl5-reboot-owner")
	if os.Getuid() != 0 || os.Getenv("DOCKER_HOST") != rebootSocket || !strings.HasPrefix(string(owner), "krl5-") ||
		strings.TrimSpace(string(rebootRead(t, "/proc/1/comm"))) != "systemd" || !localIngressIP(rebootIP) {
		t.Fatal("wrong reboot observer namespace")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(rebootRead(t, "/proc/net/route"))), "\n") {
		if cols := strings.Fields(line); len(cols) > 1 && cols[1] == "00000000" {
			t.Fatal("reboot guest has a default IPv4 route")
		}
	}
	boot := strings.TrimSpace(string(rebootRead(t, "/proc/sys/kernel/random/boot_id")))
	api, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()

	action := os.Args[len(os.Args)-1]
	if action == "seed" {
		seedRebootCase(t, ctx, api, boot)
		return
	}
	var f rebootCase
	if err := json.Unmarshal(rebootRead(t, filepath.Join(rebootRoot, "case.json")), &f); err != nil {
		t.Fatal("cannot read reboot fixture metadata")
	}
	if action == "provider" {
		serveRebootProvider(t, f)
		return
	}
	key := rebootRead(t, filepath.Join(rebootRoot, "key"))
	info, err := os.Stat(filepath.Join(rebootRoot, "key"))
	if len(key) != 32 || err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("recovery key is not in the fixture's private file")
	}
	var secret [32]byte
	copy(secret[:], key)
	ctl, err := openIngressGatewayTrial(api, filepath.Join(rebootRoot, "journal"), secret)
	if err != nil {
		t.Fatal(err)
	}
	if action == "prepare" {
		ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
		defer cancel()
		eng, err := docker.NewEngine(rebootSocket)
		if err != nil {
			t.Fatal(err)
		}
		stock := TraefikSpec([]string{f.Network}, AcmeConfig{}, PanelProvider{Endpoint: rebootURL + "/legacy", Header: trialToken, Token: f.Token})
		t.Log("creating the legacy fixture gateway")
		if err := eng.ServiceDeploy(ctx, stock); err != nil {
			t.Fatalf("could not create fixture legacy gateway: %T; context: %v", err, ctx.Err())
		}
		t.Log("waiting for the legacy fixture gateway to serve its routes")
		roots, leaf := rebootTrust(t, ctx, api)
		trialWait(t, ctx, "legacy app/panel from the original task", func(ctx context.Context) error {
			return rebootRoutes(ctx, "legacy", roots, leaf)
		})
		var epoch string
		trialWait(t, ctx, "prepare settled legacy", func(ctx context.Context) (err error) {
			epoch, err = ctl.prepare(ctx, rebootAddr, rebootPlugin, rebootURL+"/candidate", 75*time.Second)
			return err
		})
		rebootWrite(t, filepath.Join(rebootRoot, "epoch"), []byte(epoch))
		logRebootJournal(t, ctx, ctl, epoch, boot)
		return
	}
	epoch := string(rebootRead(t, filepath.Join(rebootRoot, "epoch")))
	switch action {
	case "watch":
		logRebootJournal(t, ctx, ctl, epoch, boot)
		if err := ctl.watch(ctx, epoch); err != nil {
			t.Fatal(err)
		}
		logRebootJournal(t, ctx, ctl, epoch, boot)
	case "apply":
		roots, leaf := rebootTrust(t, ctx, api)
		trialWait(t, ctx, "independent actor armed for this epoch", func(ctx context.Context) error {
			return ctl.txn(ctx, func(_ context.Context, r *ingressTrialRecord) error {
				if r.Epoch != epoch || r.Phase != ingressTrialArmed {
					return errTrialUnarmed
				}
				return ctl.checkActor(epoch)
			})
		})
		if err := ctl.apply(ctx, epoch, func(ctx context.Context) error {
			if err := probeRebootProvider(ctx, f); err != nil {
				return err
			}
			return rebootRoutes(ctx, "legacy", roots, leaf)
		}); err != nil {
			t.Fatal(err)
		}
		p := IngressPublisher{host: trialApp, key: f.GuardKey}
		trialWait(t, ctx, "actual guarded HTTP and HTTPS on replacement task", func(ctx context.Context) error {
			generation, err := p.probe(ctx, rebootAddr, roots)
			if err != nil || generation != f.Generation {
				return errors.New("candidate guard generation not loaded")
			}
			if err := rebootRoutes(ctx, "candidate", roots, leaf); err != nil {
				return err
			}
			return ctl.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
				if r.Epoch != epoch || r.Phase != ingressTrialPending {
					return errTrialPhase
				}
				task, err := ctl.candidate(ctx, r)
				if err == nil {
					t.Logf("candidate serving task=%s generation=%s; HTTP and original TLS leaf verified", task, generation)
				}
				return err
			})
		})
		logRebootJournal(t, ctx, ctl, epoch, boot)
	case "pending":
		if err := ctl.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
			if r.Epoch != epoch || r.Phase != ingressTrialPending || !time.Now().Before(r.Deadline) {
				return errTrialPhase
			}
			s, err := ctl.current(ctx, r)
			if err != nil || !reflect.DeepEqual(s.Spec, r.Candidate) {
				return errTrialChanged
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		logRebootJournal(t, ctx, ctl, epoch, boot)
	case "return", "routes":
		if f.BootID == boot {
			t.Fatal("the kernel did not reboot")
		}
		ctx, cancel := context.WithTimeout(ctx, 125*time.Second)
		defer cancel()
		for {
			err := ctl.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
				if r.Epoch != epoch || r.Phase != ingressTrialReturned {
					return errTrialSettling
				}
				s, err := ctl.current(ctx, r)
				want := r.Legacy
				want.TaskTemplate.ForceUpdate += 2
				if err != nil || s.Version.Index <= r.Version || !reflect.DeepEqual(s.Spec, want) {
					return errTrialChanged
				}
				task, err := ctl.serving(ctx, s, r.Node, r.Address)
				if err == nil {
					t.Logf("legacy serving service=%s version=%d task=%s volume=%s", s.ID, s.Version.Index, task, r.Volume)
				}
				return err
			})
			if err == nil {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("no independent recovery: %v", err)
			case <-time.After(250 * time.Millisecond):
			}
		}
		roots, leaf := rebootTrust(t, ctx, api)
		if action == "return" {
			if conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", rebootIP+":18089"); err == nil {
				conn.Close()
				t.Fatal("fixture publisher unexpectedly running during recovery")
			}
			trialWait(t, ctx, "first plain app response with publisher down", func(ctx context.Context) error {
				return checkTrialRoute(ctx, rebootIP, trialPlain, "80", "fixture-trial-app", "legacy", roots, leaf)
			})
			t.Logf("%s first observed legacy HTTP app success with provider down; strict HTTPS error: %v", time.Now().UTC().Format(time.RFC3339Nano),
				checkTrialRoute(ctx, rebootIP, trialApp, "443", "fixture-trial-app", "legacy", roots, leaf))
		} else {
			trialWait(t, ctx, "first verified HTTPS app and panel responses", func(ctx context.Context) error {
				return rebootRoutes(ctx, "legacy", roots, leaf)
			})
			t.Logf("%s HTTP app and HTTPS app/panel verified using the original fixture leaf", time.Now().UTC().Format(time.RFC3339Nano))
		}
		logRebootJournal(t, ctx, ctl, epoch, boot)
	default:
		t.Fatal("unknown reboot fixture action")
	}
}

func seedRebootCase(t *testing.T, ctx context.Context, api *client.Client, boot string) {
	t.Helper()
	info, err := api.Info(ctx)
	if err != nil || info.Swarm.Nodes != 1 || !info.Swarm.ControlAvailable || info.Driver != "vfs" {
		t.Fatalf("expected the fixture's sole vfs Swarm manager: %v", err)
	}
	if services, err := api.ServiceList(ctx, swarm.ServiceListOptions{}); err != nil || len(services) != 0 {
		t.Fatal("expected an empty reboot fixture Swarm")
	}
	for _, image := range []string{gateWhoami, "traefik:" + TraefikVersion} {
		if _, err := api.ImageInspect(ctx, image); err != nil {
			t.Fatal(err)
		}
	}
	vol, err := api.VolumeCreate(ctx, volume.CreateOptions{Name: trialACMEVolume, Driver: "local"})
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := trialCertificate(t, vol.Mountpoint)
	rebootWrite(t, filepath.Join(vol.Mountpoint, "sentinel"), []byte(rebootState))
	rebootWrite(t, filepath.Join(rebootRoot, "leaf"), leaf)
	const name = "fixture-reboot-net"
	nw, err := api.NetworkCreate(ctx, name, network.CreateOptions{Driver: "overlay", Attachable: true})
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{
		"traefik.enable": "true", "traefik.http.services.app.loadbalancer.server.port": "8191",
		"traefik.http.routers.app.rule": "Host(`" + trialApp + "`)", "traefik.http.routers.app.entrypoints": "websecure",
		"traefik.http.routers.app.tls": "true", "traefik.http.routers.app.service": "app",
		"traefik.http.routers.plain.rule": "Host(`" + trialPlain + "`)", "traefik.http.routers.plain.entrypoints": "web",
		"traefik.http.routers.plain.service": "app",
	}
	service := func(name, port string, labels map[string]string) string {
		t.Helper()
		s, err := api.ServiceCreate(ctx, swarm.ServiceSpec{Annotations: swarm.Annotations{Name: name, Labels: labels},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: gateWhoami, Args: []string{"--name=" + name, "--port=" + port}},
				Networks: []swarm.NetworkAttachmentConfig{{Target: nw.ID}}},
		}, swarm.ServiceCreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	app := service("fixture-trial-app", "8191", labels)
	service("fixture-trial-panel", "8192", nil)
	var vip string
	trialWait(t, ctx, "fixture app VIP", func(ctx context.Context) error {
		s, _, err := api.ServiceInspectWithRaw(ctx, app, swarm.ServiceInspectOptions{})
		if err != nil {
			return err
		}
		for _, a := range s.Endpoint.VirtualIPs {
			if a.NetworkID == nw.ID {
				prefix, err := netip.ParsePrefix(a.Addr)
				if err != nil {
					return err
				}
				vip = prefix.Addr().String()
				return nil
			}
		}
		return errors.New("missing fixture app VIP")
	})
	pub, err := NewIngressPublisher(trialApp)
	if err != nil {
		t.Fatal(err)
	}
	graph := trialGraph(vip, true)
	generation, err := pub.Protect(graph)
	if err != nil {
		t.Fatal(err)
	}
	encode := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal("failed to encode reboot fixture metadata")
		}
		return b
	}
	f := rebootCase{Network: name, BootID: boot, Token: rand.Text(), GuardKey: pub.key, Generation: generation,
		LegacyJSON: encode(trialGraph(vip, false)), CandidateJSON: encode(graph)}
	rebootWrite(t, filepath.Join(rebootRoot, "case.json"), encode(f))
	var key [32]byte
	rand.Read(key[:])
	rebootWrite(t, filepath.Join(rebootRoot, "key"), key[:])
	t.Logf("boot=%s volume_created=%s fixture app and panel provisioned", boot, vol.CreatedAt)
}

func serveRebootProvider(t *testing.T, f rebootCase) {
	t.Helper()
	server := http.Server{Addr: rebootIP + ":18089", ReadHeaderTimeout: 2 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(trialToken) != f.Token {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/legacy":
			_, _ = w.Write(f.LegacyJSON)
		case "/candidate":
			_, _ = w.Write(f.CandidateJSON)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	if err := server.ListenAndServe(); err != nil {
		t.Fatal(err)
	}
}

func probeRebootProvider(ctx context.Context, f rebootCase) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rebootURL+"/candidate", nil)
	if err != nil {
		return err
	}
	req.Header.Set(trialToken, f.Token)
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	res, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil || res.StatusCode != http.StatusOK || !bytes.Equal(b, f.CandidateJSON) {
		return errors.New("fixture preflight expected the protected graph")
	}
	return nil
}

func rebootRoutes(ctx context.Context, mode string, roots *x509.CertPool, leaf []byte) error {
	for _, v := range []struct{ host, port, app string }{
		{trialPlain, "80", "fixture-trial-app"}, {trialApp, "443", "fixture-trial-app"}, {trialPanel, "443", "fixture-trial-panel"},
	} {
		if err := checkTrialRoute(ctx, rebootIP, v.host, v.port, v.app, mode, roots, leaf); err != nil {
			return err
		}
	}
	return nil
}

func rebootTrust(t *testing.T, ctx context.Context, api *client.Client) (*x509.CertPool, []byte) {
	t.Helper()
	v, err := api.VolumeInspect(ctx, trialACMEVolume)
	if err != nil {
		t.Fatal(err)
	}
	leaf := rebootRead(t, filepath.Join(rebootRoot, "leaf"))
	crt := rebootRead(t, filepath.Join(v.Mountpoint, "fixture.crt"))
	p, _ := pem.Decode(crt)
	if p == nil || !bytes.Equal(p.Bytes, leaf) || string(rebootRead(t, filepath.Join(v.Mountpoint, "sentinel"))) != rebootState {
		t.Fatal("fixture ACME volume lost the original leaf or sentinel")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(crt) {
		t.Fatal("cannot load the original fixture certificate")
	}
	return roots, leaf
}

func logRebootJournal(t *testing.T, ctx context.Context, ctl *ingressGatewayTrial, epoch, boot string) {
	t.Helper()
	if err := ctl.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		if r.Epoch != epoch || r.Epoch == "" {
			return errTrialEpoch
		}
		journal := rebootRead(t, filepath.Join(rebootRoot, "journal", "trial"))
		t.Logf("%s boot=%s phase=%s epoch=%s deadline=%s service=%s expected_version=%d journal_bytes=%d",
			time.Now().UTC().Format(time.RFC3339Nano), boot, r.Phase, r.Epoch, r.Deadline.UTC().Format(time.RFC3339Nano), r.Service, r.Version, len(journal))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func rebootRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rebootWrite(t *testing.T, path string, b []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(b)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		t.Fatal(err)
	}
}
