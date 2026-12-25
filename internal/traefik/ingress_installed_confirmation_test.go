package traefik

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
)

func installedConfirmationFixture(t *testing.T) (*InstalledIngressTrial, *ingressTrialRecord, func() *InstalledIngressTrial, *atomic.Bool) {
	t.Helper()
	const host, addr = "app.example.test", "127.0.0.1:443"
	taskSpec := swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "traefik:fixture", Args: []string{"--entrypoints.websecure.address=:443"}}, ForceUpdate: 2}
	spec := swarm.ServiceSpec{Annotations: swarm.Annotations{Name: ServiceName}, TaskTemplate: taskSpec,
		Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: new(uint64(1))}},
		EndpointSpec: &swarm.EndpointSpec{Ports: []swarm.PortConfig{
			{Protocol: swarm.PortConfigProtocolTCP, PublishedPort: 80, TargetPort: 80, PublishMode: swarm.PortConfigPublishModeHost},
			{Protocol: swarm.PortConfigProtocolTCP, PublishedPort: 443, TargetPort: 443, PublishMode: swarm.PortConfigPublishModeHost},
		}}}
	var replaced atomic.Bool
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		task := "confirmed-task"
		if replaced.Load() {
			task = "replacement-task"
		}
		switch strings.TrimPrefix(r.URL.Path, "/v1.47") {
		case "/info":
			fmt.Fprint(w, `{"Swarm":{"NodeID":"manager","ControlAvailable":true,"Managers":1,"Cluster":{"ID":"cluster"}}}`)
		case "/services/gateway":
			json.NewEncoder(w).Encode(swarm.Service{ID: "gateway", Meta: swarm.Meta{Version: swarm.Version{Index: 2}}, Spec: spec, UpdateStatus: &swarm.UpdateStatus{State: swarm.UpdateStateCompleted}})
		case "/volumes/" + trialACMEVolume:
			fmt.Fprintf(w, `{"Name":%q,"Driver":"local","Scope":"local","CreatedAt":"created","Mountpoint":"/acme"}`, trialACMEVolume)
		case "/tasks":
			json.NewEncoder(w).Encode([]swarm.Task{{ID: task, NodeID: "manager", ServiceID: "gateway", Spec: taskSpec,
				Status: swarm.TaskStatus{State: swarm.TaskStateRunning, ContainerStatus: &swarm.ContainerStatus{ContainerID: "box"}}}})
		case "/containers/box/json":
			fmt.Fprintf(w, `{"State":{"Running":true},"Config":{"Cmd":["--entrypoints.websecure.address=:443"],"Labels":{"com.docker.swarm.task.id":%q}},"NetworkSettings":{"Ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"80"}],"443/tcp":[{"HostIp":"0.0.0.0","HostPort":"443"}]}}}`, task)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(engine.Close)
	api, err := client.NewClientWithOpts(client.WithHost(engine.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Close() })
	dir := filepath.Join(t.TempDir(), "trial")
	trial, err := OpenInstalledIngressTrial(api, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	var intent installedIngressIntent
	if err := json.Unmarshal([]byte(`{"GatewayTask":"confirmed-task","Key":"fixture","Generation":"confirmed"}`), &intent); err != nil {
		t.Fatal(err)
	}
	intent.InstalledIngressPlan = InstalledIngressPlan{Host: host, App: &InstalledIngressApp{Address: addr}, ACME: &InstalledIngressACME{LetsEncrypt: true}}
	record := &ingressTrialRecord{Epoch: "live", Phase: ingressTrialConfirmed, Service: "gateway", Cluster: "cluster", Node: "manager", Volume: "created|/acme", Address: addr, OldTask: "legacy", Version: 1, Candidate: spec, Installed: &intent}
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	return trial, record, func() *InstalledIngressTrial {
		t.Helper()
		fresh, err := OpenInstalledIngressTrial(api, dir, false)
		if err != nil {
			t.Fatal(err)
		}
		return fresh
	}, &replaced
}

func TestInstalledIngressRejectsUncleanAdmissionRestart(t *testing.T) {
	trial, record, reopen, _ := installedConfirmationFixture(t)
	if err := json.Unmarshal([]byte(`{"GatewayAdmissionRunning":true}`), record.Installed); err != nil {
		t.Fatal(err)
	}
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	fresh := reopen()
	if task, err := fresh.ValidateAppACME(t.Context(), record.Epoch, record.Address, record.Installed.Host); err == nil {
		t.Fatalf("unclosed admission allowed a fresh process to reuse %q", task)
	}
}

func TestInstalledIngressDeployNeedsCurrentSnapshotAtJournalWrite(t *testing.T) {
	trial, record, _, _ := installedConfirmationFixture(t)
	view, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pub := trial.AppPublisher(view, "", "")
	pub.ready.Store(&ingressSnapshot{generation: "live", until: time.Now().Add(time.Minute)})
	if err := trial.OpenAppAdmission(t.Context(), record.Epoch, "confirmed-task", "live", pub); err != nil {
		t.Fatal(err)
	}
	pub.Invalidate()
	plan := InstalledIngressDeploy{ID: 7, Name: "standby"}
	if attempted, err := trial.BeginAppHandoff(t.Context(), view, plan, pub, func() bool { return false }); err == nil || attempted {
		t.Fatal("wrote the handoff plan without the ready gateway snapshot")
	}
	current, err := trial.View(t.Context())
	if err != nil || current.Deploy != nil || current.Handoff != "" {
		t.Fatalf("refused Deploy left an installed handoff: %v", err)
	}
}

func TestInstalledIngressRotationUsesLiveAdmissionOwner(t *testing.T) {
	trial, record, reopen, _ := installedConfirmationFixture(t)
	record.Installed.App.GatewayCert = [32]byte{1}
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	view, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pub := trial.AppPublisher(view, "", "")
	pub.ready.Store(&ingressSnapshot{generation: "live", until: time.Now().Add(time.Minute)})
	if err := trial.OpenAppAdmission(t.Context(), view.Epoch, "confirmed-task", "live", pub); err != nil {
		t.Fatal(err)
	}
	operator := reopen()
	if err := operator.BeginGatewayRotation(t.Context(), view, [32]byte{2}, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("operator cannot stage live rotation: %v", err)
	}
	rotating, err := operator.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := operator.CommitGatewayRotation(t.Context(), rotating); !errors.Is(err, errAppProofLost) {
		t.Fatalf("a non-owner could commit the rotation: %v", err)
	}
	if err := trial.CommitGatewayRotation(t.Context(), rotating); err != nil {
		t.Fatalf("live owner cannot commit the rotation: %v", err)
	}
}

func TestInstalledIngressAdmissionContinuity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wantHold bool
	}{
		{"bootstrap old generation", false},
		{"missing snapshot with live proof", false},
		{"missing snapshot and lost proof", true},
		{"expired snapshot and lost proof", true},
		{"superseded snapshot and lost proof", true},
		{"shutdown during probe", false},
		{"proof loss could not be saved", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trial, record, reopen, _ := installedConfirmationFixture(t)
			view, err := trial.View(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			pub := trial.AppPublisher(view, "", "")
			publish := func(generation string) {
				pub.ready.Store(&ingressSnapshot{generation: generation, until: time.Now().Add(time.Minute)})
			}
			publish("live-generation")
			if tc.name != "bootstrap old generation" {
				if err := trial.OpenAppAdmission(t.Context(), record.Epoch, "confirmed-task", "live-generation", pub); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dir := trial.trial.dir
			moved := dir + "-unavailable"
			switch {
			case strings.HasPrefix(tc.name, "missing snapshot"):
				pub.ready.Store(nil)
			case strings.HasPrefix(tc.name, "expired snapshot"):
				pub.ready.Store(&ingressSnapshot{generation: "live-generation", until: time.Now().Add(-time.Minute)})
			}
			probeFailure := errors.New("fixture gateway lost proof")
			probes := 0
			observe := func(ctx context.Context, probe func(context.Context) (string, string, error)) error {
				return trial.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
					_, _, err := trial.observeAppReady(ctx, r, pub, func() bool { return true }, probe)
					return err
				})
			}
			err = observe(ctx, func(ctx context.Context) (string, string, error) {
				probes++
				switch tc.name {
				case "bootstrap old generation":
					return "confirmed-task", "previous-generation", nil
				case "missing snapshot with live proof":
					return "confirmed-task", "live-generation", nil
				case "superseded snapshot and lost proof":
					if probes == 1 {
						publish("replacement-generation")
						return "confirmed-task", "live-generation", nil
					}
				case "shutdown during probe":
					cancel()
					return "", "", ctx.Err()
				case "proof loss could not be saved":
					if err := os.Rename(dir, moved); err != nil {
						t.Fatal(err)
					}
				}
				return "", "", probeFailure
			})
			if tc.name == "proof loss could not be saved" {
				if err := os.Rename(moved, dir); err != nil {
					t.Fatal(err)
				}
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected failure before journal replacement, got %v", err)
				}
			}
			if err == nil || errors.Is(err, errAppProofLost) != tc.wantHold {
				t.Fatalf("initial observation: %v; want denied with durable hold=%t", err, tc.wantHold)
			}
			publish("live-generation")
			healthy := func(context.Context) (string, string, error) { return "confirmed-task", "live-generation", nil }
			if err := observe(t.Context(), healthy); (err != nil) != tc.wantHold {
				t.Fatalf("recovered proof: %v; want refused=%t", err, tc.wantHold)
			}
			if err := trial.CloseAppAdmission(t.Context(), record.Epoch); err != nil {
				t.Fatal(err)
			}
			fresh := reopen()
			if err := fresh.OpenAppAdmission(t.Context(), record.Epoch, "confirmed-task", "live-generation", pub); (err != nil) != tc.wantHold {
				t.Fatalf("new process admission: %v; want refused=%t", err, tc.wantHold)
			}
			if tc.wantHold {
				plan := InstalledIngressDeploy{ID: 7, Name: "standby"}
				if attempted, err := fresh.BeginAppHandoff(t.Context(), view, plan, pub, func() bool { return true }); err == nil || attempted {
					t.Fatal("a new Deploy was accepted after loss of proof")
				}
			}
		})
	}
}

func TestInstalledIngressDoesNotAdmitReplacementGateway(t *testing.T) {
	trial, record, reopen, replaced := installedConfirmationFixture(t)
	intent, spec := record.Installed, record.Candidate
	host, addr := intent.Host, record.Address
	if task, err := trial.ValidateAppACME(t.Context(), "live", addr, host); err != nil || task != "confirmed-task" {
		t.Fatalf("confirmed gateway not recognized: %q %v", task, err)
	}
	replaced.Store(true)
	trial = reopen()
	if task, err := trial.ValidateAppACME(t.Context(), "live", addr, host); err == nil {
		t.Fatalf("replacement inherited gateway confirmation: %q", task)
	}
	view, err := trial.View(t.Context())
	if err != nil || view.Released {
		t.Fatalf("lost gateway confirmation released ownership: %v", err)
	}
	j := InstalledIngressDeploy{ID: 7, Name: "standby"}
	if attempted, err := trial.BeginAppHandoff(t.Context(), view, j, trial.AppPublisher(view, "", ""), func() bool { return true }); err == nil || attempted {
		t.Error("a new deployment was admitted after losing the confirmed task")
	}
	replaced.Store(false)
	if err := json.Unmarshal([]byte(`{"GatewayProofLost":true}`), &intent); err != nil {
		t.Fatal(err)
	}
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	trial = reopen()
	if task, err := trial.ValidateAppACME(t.Context(), "live", addr, host); err == nil {
		t.Errorf("same task inherited invalidated gateway proof: %q", task)
	}

	record.Phase = ingressTrialReturned
	record.Legacy = spec
	record.Legacy.TaskTemplate.ForceUpdate = 0
	intent.ACME = nil
	intent.Draining, intent.Quiesced = true, true
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	wrongLeaf := errors.New("fixture direct route changed leaf")
	if err := trial.Release(t.Context(), record.Epoch, func(context.Context) error { return wrongLeaf }); !errors.Is(err, wrongLeaf) {
		t.Fatalf("release without pinned leaf evidence: %v", err)
	}
	view, err = trial.View(t.Context())
	if err != nil || view.Released {
		t.Fatalf("unverified return released ownership: %v", err)
	}
	if err := trial.Release(t.Context(), record.Epoch, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	view, err = trial.View(t.Context())
	if err != nil || !view.Released {
		t.Fatalf("verified return did not release ownership: %v", err)
	}
}
