package traefik

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
)

func TestInstalledIngressDoesNotAdmitReplacementGateway(t *testing.T) {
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
	defer engine.Close()
	api, err := client.NewClientWithOpts(client.WithHost(engine.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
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
	if task, err := trial.ValidateAppACME(t.Context(), "live", addr, host); err != nil || task != "confirmed-task" {
		t.Fatalf("confirmed gateway not recognized: %q %v", task, err)
	}
	replaced.Store(true)
	trial, err = OpenInstalledIngressTrial(api, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if task, err := trial.ValidateAppACME(t.Context(), "live", addr, host); err == nil {
		t.Fatalf("replacement inherited gateway confirmation: %q", task)
	}
	view, err := trial.View(t.Context())
	if err != nil || view.Released {
		t.Fatalf("lost gateway confirmation released ownership: %v", err)
	}
	j := InstalledIngressDeploy{ID: 7, Name: "standby"}
	if attempted, err := trial.BeginAppHandoff(t.Context(), view, j); err == nil || attempted {
		t.Error("a new deployment was admitted after losing the confirmed task")
	}
	replaced.Store(false)
	if err := json.Unmarshal([]byte(`{"GatewayProofLost":true}`), &intent); err != nil {
		t.Fatal(err)
	}
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	trial, err = OpenInstalledIngressTrial(api, dir, false)
	if err != nil {
		t.Fatal(err)
	}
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
