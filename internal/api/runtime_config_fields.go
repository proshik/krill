package api

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/proshik/krill/internal/appmetrics"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/volume"
)

type VolumeChange struct {
	Action    string  `json:"action"`
	Name      string  `json:"name"`
	MountPath *string `json:"mount_path,omitempty"`
	Owner     *string `json:"owner,omitempty"`
}

func (v *VolumeChange) save(ctx context.Context, q *db.Queries, a db.Application, eng docker.Engine) error {
	name := strings.ToLower(strings.TrimSpace(v.Name))
	if name == "" {
		return Invalid("volume name required")
	}
	switch v.Action {
	case "add":
		if v.MountPath == nil {
			return Invalid("mount_path required")
		}
	case "owner":
		if v.Owner == nil || v.MountPath != nil {
			return Invalid("specify only the new owner")
		}
	case "detach":
		if v.Owner != nil || v.MountPath != nil {
			return Invalid("detach takes only a volume name")
		}
	default:
		return Invalid("volume action must be add, owner or detach")
	}
	var owner *string
	if v.Owner != nil {
		_, _, normalized, err := volume.ParseOwner(*v.Owner)
		if err != nil {
			return Invalid("invalid volume owner")
		}
		if normalized != "" {
			if err := CheckVolumePlacement(ctx, q, eng, a); err != nil {
				return err
			}
			owner = &normalized
		}
	}
	if v.Action == "add" {
		path := strings.TrimSpace(*v.MountPath)
		if strings.ContainsAny(path, "\x00\r\n") || volume.ValidateAppVolume(name, path) != nil {
			return Invalid("invalid volume name or mount path")
		}
		_, err := q.CreateVolume(ctx, db.CreateVolumeParams{ApplicationID: a.ID, Name: name, MountPath: path, Owner: owner})
		return err
	}
	volumes, err := q.ListVolumesByApplication(ctx, a.ID)
	if err != nil {
		return err
	}
	for _, vol := range volumes {
		if vol.Name != name {
			continue
		}
		if v.Action == "owner" {
			return q.SetVolumeOwner(ctx, db.SetVolumeOwnerParams{ID: vol.ID, Owner: owner})
		}
		backups, err := q.ListVolumeBackupsByVolume(ctx, vol.ID)
		if err != nil {
			return err
		}
		if len(backups) > 0 {
			return Conflict("volume has backup schedules")
		}
		return q.DeleteVolume(ctx, vol.ID)
	}
	return NotFound("volume not found on application")
}

type PortChange struct {
	Action        string `json:"action"`
	HostPort      int32  `json:"host_port"`
	Protocol      string `json:"protocol"`
	ContainerPort *int32 `json:"container_port,omitempty"`
}

var (
	ErrMetricsPort   = errors.New("container port reserved for metrics")
	ErrPublishedPort = errors.New("host port already in use")
)

func CheckPublishedPort(ctx context.Context, q *db.Queries, p db.CreateAppPortParams) error {
	if p.Protocol == "tcp" {
		n, err := q.CountMetricsEndpointsByPort(ctx, db.CountMetricsEndpointsByPortParams{ApplicationID: p.ApplicationID, Port: p.ContainerPort})
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrMetricsPort
		}
		n, err = q.CountDBInstancesByExternalPort(ctx, &p.HostPort)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrPublishedPort
		}
	}
	n, err := q.CountAppPortsByHostPort(ctx, db.CountAppPortsByHostPortParams{HostPort: p.HostPort, Protocol: p.Protocol})
	if err != nil {
		return err
	}
	if n > 0 {
		return ErrPublishedPort
	}
	return nil
}

func (p *PortChange) save(ctx context.Context, q *db.Queries, a db.Application) error {
	if !appmetrics.ValidPort(int(p.HostPort)) || (p.Protocol != "tcp" && p.Protocol != "udp") {
		return Invalid("expected host_port 1..65535 and protocol tcp or udp")
	}
	if p.Action == "remove" && p.ContainerPort == nil {
		ports, err := q.ListAppPorts(ctx, a.ID)
		if err != nil {
			return err
		}
		for _, port := range ports {
			if port.HostPort == p.HostPort && port.Protocol == p.Protocol {
				return q.DeleteAppPort(ctx, db.DeleteAppPortParams{ID: port.ID, ApplicationID: a.ID})
			}
		}
		return NotFound("port not found on application")
	}
	if p.Action != "add" || p.ContainerPort == nil || !appmetrics.ValidPort(int(*p.ContainerPort)) {
		return Invalid("add requires container_port 1..65535; omit it for remove")
	}
	params := db.CreateAppPortParams{ApplicationID: a.ID, HostPort: p.HostPort, Protocol: p.Protocol, ContainerPort: *p.ContainerPort}
	if err := CheckPublishedPort(ctx, q, params); err != nil {
		if err == ErrMetricsPort || err == ErrPublishedPort {
			return Conflict(err.Error())
		}
		return err
	}
	_, err := q.CreateAppPort(ctx, params)
	return err
}

type HealthChange struct {
	Command     *string `json:"command,omitempty"`
	Interval    *string `json:"interval,omitempty"`
	Timeout     *string `json:"timeout,omitempty"`
	StartPeriod *string `json:"start_period,omitempty"`
	Retries     *int32  `json:"retries,omitempty"`
}

var (
	ErrHealthCommand  = Invalid("expected a single-line healthcheck command")
	ErrHealthDuration = Invalid("invalid healthcheck duration")
	ErrHealthRetries  = Invalid("invalid healthcheck retries")
)

func (h *HealthChange) save(ctx context.Context, q *db.Queries, a db.Application) error {
	p := advancedSettings(a)
	if err := h.Apply(&p); err != nil {
		return err
	}
	return q.UpdateApplicationAdvanced(ctx, p)
}

// Apply patches a locked API snapshot or populates a fresh full form.
func (h *HealthChange) Apply(a *db.UpdateApplicationAdvancedParams) error {
	timing := h.Interval != nil || h.Timeout != nil || h.StartPeriod != nil || h.Retries != nil
	if h.Command == nil && !timing {
		return Invalid("no healthcheck fields supplied")
	}
	if h.Command != nil {
		cmd := strings.TrimSpace(*h.Command)
		if strings.ContainsAny(cmd, "\r\n\x00") {
			return ErrHealthCommand
		}
		a.HealthcheckCmd = &cmd
	}
	if a.HealthcheckCmd == nil || strings.TrimSpace(*a.HealthcheckCmd) == "" {
		if timing {
			return Invalid("healthcheck timing requires a configured command")
		}
		a.HealthcheckCmd, a.HealthcheckInterval, a.HealthcheckTimeout, a.HealthcheckStartPeriod, a.HealthcheckRetries = nil, nil, nil, nil, nil
	}
	for _, pair := range []struct {
		in       *string
		dst      **string
		headroom time.Duration
	}{
		{h.Interval, &a.HealthcheckInterval, 0},
		{h.Timeout, &a.HealthcheckTimeout, 0},
		// The deployer adds a minute to the start period for convergence.
		{h.StartPeriod, &a.HealthcheckStartPeriod, time.Minute},
	} {
		if pair.in == nil {
			continue
		}
		v := strings.TrimSpace(*pair.in)
		if v == "" {
			*pair.dst = nil
			continue
		}
		d, err := time.ParseDuration(v)
		if err != nil || (d != 0 && d < time.Millisecond) || d > math.MaxInt64-pair.headroom {
			return ErrHealthDuration
		}
		*pair.dst = &v
	}
	if h.Retries != nil {
		if *h.Retries < 0 {
			return ErrHealthRetries
		}
		a.HealthcheckRetries = h.Retries
	}
	return nil
}

func advancedSettings(a db.Application) db.UpdateApplicationAdvancedParams {
	return db.UpdateApplicationAdvancedParams{
		ID: a.ID, Command: a.Command, PredeployCommand: a.PredeployCommand,
		MemoryLimit: a.MemoryLimit, CpuLimit: a.CpuLimit, Replicas: a.Replicas,
		RestartCondition: a.RestartCondition, RestartMaxAttempts: a.RestartMaxAttempts,
		HealthcheckCmd: a.HealthcheckCmd, HealthcheckInterval: a.HealthcheckInterval,
		HealthcheckTimeout: a.HealthcheckTimeout, HealthcheckRetries: a.HealthcheckRetries,
		HealthcheckStartPeriod: a.HealthcheckStartPeriod,
	}
}
