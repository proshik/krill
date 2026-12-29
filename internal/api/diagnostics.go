package api

import (
	"context"
	"time"
)

type diagnostics struct {
	instanceURL     func(context.Context) string
	metricsInterval time.Duration
	selfComponentFn func() string
	gateway         Gateway
}

// SetInstanceURL wires the installation's externally reachable base URL (the
// one webhook addresses use), reported by Whoami.
func (s *Service) SetInstanceURL(fn func(context.Context) string) { s.instanceURL = fn }

// SetMetricsInterval tells AppStatus how often the monitoring sampler
// records, so it can tell a current usage sample from a stale one.
func (s *Service) SetMetricsInterval(d time.Duration) { s.metricsInterval = d }

func (s *Service) SetSelfComponentFn(fn func() string) { s.selfComponentFn = fn }

// SetGateway wires what DomainStatus knows about Krill's own gateway.
func (s *Service) SetGateway(g Gateway) { s.gateway = g }
