package api

import (
	"context"
	"math"
	"strings"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
)

type ResourceChange struct {
	MemoryLimit        *string `json:"memory_limit,omitempty"`
	CPULimit           *string `json:"cpu_limit,omitempty"`
	Replicas           *int32  `json:"replicas,omitempty"`
	RestartCondition   *string `json:"restart_condition,omitempty"`
	RestartMaxAttempts *int32  `json:"restart_max_attempts,omitempty"`
}

var (
	ErrMemoryLimit      = Invalid("invalid memory limit (minimum 6 MiB)")
	ErrCPULimit         = Invalid("invalid CPU limit (minimum 0.01)")
	ErrReplicas         = Invalid("replicas must be between 1 and 20")
	ErrRestartCondition = Invalid("expected restart condition any, on-failure or none")
	ErrRestartAttempts  = Invalid("restart attempts must be between 0 and 2147483647")
)

func setLimit(dst **string, in *string, parse func(string) (int64, error), minimum int64, invalid error) error {
	if in == nil {
		return nil
	}
	v := strings.TrimSpace(*in)
	if v == "" {
		*dst = nil
		return nil
	}
	// Both Docker parsers convert float64 to int64. Overflow can saturate
	// at MaxInt64 on arm64, a value no in-range float64 represents.
	n, err := parse(v)
	if err != nil || n < minimum || n == math.MaxInt64 {
		return invalid
	}
	*dst = &v
	return nil
}

// SaveAdvanced writes the complete panel form or patches a locked snapshot.
// Callers supply the other Advanced fields and enforce their own access gate.
func (c ResourceChange) SaveAdvanced(ctx context.Context, q *db.Queries, p db.UpdateApplicationAdvancedParams) error {
	// Swarm admission alone does not enforce Linux's 6 MiB memory floor or
	// the 1 ms minimum quota at Docker's 100 ms CPU period.
	if err := setLimit(&p.MemoryLimit, c.MemoryLimit, docker.ParseMemoryBytes, 6<<20, ErrMemoryLimit); err != nil {
		return err
	}
	if err := setLimit(&p.CpuLimit, c.CPULimit, docker.ParseNanoCPUs, 10_000_000, ErrCPULimit); err != nil {
		return err
	}
	if c.Replicas != nil {
		if *c.Replicas < 1 || *c.Replicas > 20 {
			return ErrReplicas
		}
		p.Replicas = *c.Replicas
	}
	if c.RestartCondition != nil {
		switch *c.RestartCondition {
		case "any", "on-failure", "none":
			p.RestartCondition = *c.RestartCondition
		default:
			return ErrRestartCondition
		}
	}
	if c.RestartMaxAttempts != nil {
		if *c.RestartMaxAttempts < 0 {
			return ErrRestartAttempts
		}
		p.RestartMaxAttempts = *c.RestartMaxAttempts
	}
	return q.UpdateApplicationAdvanced(ctx, p)
}

func CheckResourceIngress(ctx context.Context, q *db.Queries, appID int64) error {
	domains, err := q.ListDomainsByApplication(ctx, appID)
	if err != nil {
		return err
	}
	for _, d := range domains {
		if d.ViaRelay {
			return &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
		}
	}
	return nil
}

func (s *Service) LockResourceWrite(ctx context.Context) (func(), error) {
	if s.ingressRead != nil || s.ingressDeploy != nil {
		return nil, &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
	}
	if s.domainWriteLock == nil {
		return func() {}, nil
	}
	release, err := s.domainWriteLock(ctx)
	if err != nil {
		return nil, &Error{Code: CodeIngressLocked, Message: "gateway ownership could not be verified"}
	}
	return release, nil
}
