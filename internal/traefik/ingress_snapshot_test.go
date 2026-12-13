package traefik

import (
	"context"
	"testing"
	"time"
)

func TestIngressSnapshotFenceRejectsInFlightPublication(t *testing.T) {
	p, err := NewIngressSnapshotPublisher("scope.example.test")
	if err != nil {
		t.Fatal(err)
	}
	graph := func(context.Context) (map[string]any, error) {
		return map[string]any{"http": map[string]any{"routers": map[string]any{"test": map[string]any{"rule": "Host(`scope.example.test`)"}}}}, nil
	}
	before, err := p.Refresh(t.Context(), graph)
	if err != nil {
		t.Fatal(err)
	}
	enter, release, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := p.Refresh(t.Context(), func(ctx context.Context) (map[string]any, error) {
			close(enter)
			<-release
			return graph(ctx)
		})
		result <- err
	}()
	<-enter
	fenced := make(chan struct{})
	go func() { p.Invalidate(); close(fenced) }()
	select {
	case <-fenced:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("withdrawal blocked on a provider poll")
	}
	close(release)
	if err := <-result; err == nil {
		t.Fatal("a graph prepared before the fence became ready afterward")
	}
	after, err := p.Refresh(t.Context(), graph)
	if err != nil || after == before {
		t.Fatalf("recovery reused the fenced generation: %v", err)
	}
	stable, err := p.Refresh(t.Context(), graph)
	if err != nil || stable != after {
		t.Fatalf("unchanged graph did not retain its generation: %v", err)
	}
}
