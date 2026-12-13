package docker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"
)

func TestLegacyGatewayWriterRespectsIngressEpoch(t *testing.T) {
	for _, tc := range []struct {
		name, epoch string
		fenced      bool
	}{
		{name: "absent"},
		{name: "owned", epoch: "trial-epoch", fenced: true},
		{name: "malformed", epoch: "malformed", fenced: true},
		{name: "empty", fenced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/services"):
					s := swarm.Service{ID: "gateway-id", Meta: swarm.Meta{Version: swarm.Version{Index: 42}}}
					s.Spec.Name = "krill-traefik"
					if tc.fenced {
						s.Spec.Labels = map[string]string{IngressGatewayEpochLabel: tc.epoch}
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode([]swarm.Service{s})
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/services/gateway-id/update"):
					writes.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte("{}"))
				default:
					t.Errorf("unexpected Docker request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer api.Close()
			cli, err := client.NewClientWithOpts(client.WithHost(api.URL))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			engine := &dockerEngine{cli: cli}
			err = engine.ServiceDeploy(t.Context(), ServiceSpec{Name: "krill-traefik", Image: "traefik:v3.6.1"})
			if !tc.fenced {
				if err != nil || writes.Load() != 1 {
					t.Fatalf("legacy deploy: writes=%d err=%v", writes.Load(), err)
				}
			} else if err == nil || writes.Load() != 0 {
				t.Fatalf("legacy writer changed a fenced gateway: writes=%d err=%v", writes.Load(), err)
			}
		})
	}
}
