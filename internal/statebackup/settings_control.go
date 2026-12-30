package statebackup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/secret"
)

var (
	ErrStaleRevision      = errors.New("state backup settings revision changed")
	ErrConfirmation       = errors.New("state backup confirmation required")
	ErrProtectedInput     = errors.New("protected state backup credentials required")
	ErrInvalidTarget      = errors.New("invalid state backup target")
	ErrRecipientNamespace = errors.New("changing the recipient requires a separate bucket or prefix")
)

type Target struct {
	Endpoint  string `json:"endpoint"`
	Bucket    string `json:"bucket"`
	Region    string `json:"region"`
	Prefix    string `json:"prefix"`
	Recipient string `json:"recipient"`
	Schedule  string `json:"schedule"`
	Retention int    `json:"retention"`
}

func (v Settings) Target() Target {
	return Target{Endpoint: v.Endpoint, Bucket: v.Bucket, Region: v.Region, Prefix: v.Prefix,
		Recipient: v.Recipient, Schedule: v.Schedule, Retention: v.Retention}
}

func (v Target) normalize() (Target, error) {
	v.Endpoint = strings.TrimSpace(v.Endpoint)
	if v.Endpoint != "" {
		u, err := url.Parse(v.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" ||
			strings.ContainsAny(u.Path, "\\\r\n\t") || (u.Path != "" && path.Clean(u.Path) != strings.TrimRight(u.Path, "/") && u.Path != "/") {
			return Target{}, ErrInvalidTarget
		}
		host := strings.ToLower(u.Hostname())
		if u.Port() != "" && !(u.Scheme == "https" && u.Port() == "443" || u.Scheme == "http" && u.Port() == "80") {
			host = net.JoinHostPort(host, u.Port())
		} else if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		u.Host, u.Path = host, strings.TrimRight(u.Path, "/")
		v.Endpoint = u.String()
	}
	v.Bucket = strings.TrimSpace(v.Bucket)
	v.Region = strings.TrimSpace(v.Region)
	if v.Region == "" {
		v.Region = "us-east-1"
	}
	v.Prefix = strings.Trim(strings.TrimSpace(v.Prefix), "/")
	for _, field := range []string{v.Bucket, v.Region, v.Prefix} {
		if strings.ContainsAny(field, "\\\r\n\t\x00") || len(field) > 512 {
			return Target{}, ErrInvalidTarget
		}
	}
	if v.Bucket == "" {
		return Target{}, ErrBucketRequired
	}
	if strings.ContainsAny(v.Bucket, "/:@?%#") || v.Bucket == "." || v.Bucket == ".." ||
		(v.Prefix != "" && (path.Clean(v.Prefix) != v.Prefix || v.Prefix == ".." || strings.HasPrefix(v.Prefix, "../") || v.Prefix == ".")) {
		return Target{}, ErrInvalidTarget
	}
	var err error
	v.Recipient, err = NormalizeRecipient(v.Recipient)
	if err != nil {
		return Target{}, err
	}
	v.Schedule, err = normalizePolicy(v.Schedule, v.Retention)
	return v, err
}

func normalizePolicy(schedule string, retention int) (string, error) {
	if retention < 1 || retention > 1000 {
		return "", ErrRetention
	}
	schedule = strings.TrimSpace(schedule)
	if schedule == "off" || schedule == "" {
		return "", nil
	}
	if len(schedule) > 256 || strings.ContainsAny(schedule, "\r\n\x00") {
		return "", ErrInvalidSchedule
	}
	out, err := backup.CronForPreset("custom", schedule)
	if err != nil {
		return "", ErrInvalidSchedule
	}
	return out, nil
}

func (s *Service) sign(values ...any) string {
	b, _ := json.Marshal(values)
	mac := hmac.New(sha256.New, []byte(s.revisionKey))
	mac.Write(b)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) Revision(v Settings) string { return s.sign("revision", v.Version) }

func (s *Service) readRevision(ctx context.Context, expected string) (Settings, error) {
	v, err := s.store.LoadView(ctx)
	if err != nil {
		return Settings{}, errSettings
	}
	if expected == "" || !hmac.Equal([]byte(expected), []byte(s.Revision(v))) {
		return Settings{}, ErrStaleRevision
	}
	return v, nil
}

type TargetPreview struct {
	Target              Target `json:"target"`
	Confirmation        string `json:"confirmation,omitempty"`
	RequiresCredentials bool   `json:"requires_credentials"`
}

func candidate(v Settings, in Target) (Target, bool, error) {
	t, err := in.normalize()
	if err != nil {
		return Target{}, false, err
	}
	old, err := v.Target().normalize()
	if v.Ready() && v.Recipient != t.Recipient && strings.TrimSpace(v.Bucket) == t.Bucket &&
		ScheduledDir(v.Prefix) == ScheduledDir(t.Prefix) {
		return Target{}, false, ErrRecipientNamespace
	}
	changed := err != nil || old.Endpoint != t.Endpoint || old.Bucket != t.Bucket || old.Region != t.Region || old.Prefix != t.Prefix ||
		(v.Endpoint == "" && v.Region == "")
	return t, changed || !v.HasSecretKey || v.AccessKey == "", nil
}

func (s *Service) PreviewTarget(ctx context.Context, actor, expected string, in Target, protected bool) (TargetPreview, error) {
	v, err := s.readRevision(ctx, expected)
	if err != nil {
		return TargetPreview{}, err
	}
	t, needs, err := candidate(v, in)
	if err != nil {
		return TargetPreview{}, err
	}
	p := TargetPreview{Target: t, RequiresCredentials: needs}
	if protected {
		stamp := strconv.FormatInt(time.Now().Unix(), 10)
		p.Confirmation = stamp + "." + s.sign("target", actor, expected, stamp, t)
	}
	return p, nil
}

type SettingsWriter struct {
	*Service
	guard func(context.Context, func(Store) error) error
}

func (s *Service) SettingsWriter(guard func(context.Context, func(Store) error) error) SettingsWriter {
	return SettingsWriter{Service: s, guard: guard}
}

func (s SettingsWriter) guarded(ctx context.Context, write func(Store) error) error {
	if s.guard != nil {
		return s.guard(ctx, write)
	}
	if write == nil {
		return nil
	}
	return write(s.store)
}

type probeGrantError struct{ error }

func (s SettingsWriter) probe(ctx context.Context, d backup.Destination) error {
	var err error
	if s.guard == nil {
		err = backup.CheckAccess(ctx, d, s.allowPrivate)
	} else {
		err = backup.CheckAccessGuarded(ctx, d, s.allowPrivate, func(ctx context.Context) error {
			if err := s.guarded(ctx, nil); err != nil {
				return &probeGrantError{err}
			}
			return nil
		})
	}
	var denied *probeGrantError
	switch {
	case errors.As(err, &denied):
		return denied.error
	case err != nil:
		return &StorageError{Msg: "storage access could not be verified"}
	default:
		return nil
	}
}

func (s *Service) ApplyTarget(ctx context.Context, actor, expected, confirmation string, in Target, accessKey, secretKey string) error {
	return s.SettingsWriter(nil).ApplyTarget(ctx, actor, expected, confirmation, in, accessKey, secretKey)
}

func (s SettingsWriter) ApplyTarget(ctx context.Context, actor, expected, confirmation string, in Target, accessKey, secretKey string) error {
	release, err := s.claimRun()
	if err != nil {
		return err
	}
	defer release()
	v, err := s.readRevision(ctx, expected)
	if err != nil {
		return err
	}
	t, needs, err := candidate(v, in)
	if err != nil {
		return err
	}
	stamp, mac, _ := strings.Cut(confirmation, ".")
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	age := time.Since(time.Unix(seconds, 0))
	if err != nil || age < 0 || age > 5*time.Minute || !hmac.Equal([]byte(mac), []byte(s.sign("target", actor, expected, stamp, t))) {
		return ErrConfirmation
	}
	accessKey = strings.TrimSpace(accessKey)
	if (accessKey == "") != (secretKey == "") || (accessKey != "" && !secret.Enabled()) ||
		(needs && (accessKey == "" || accessKey == v.AccessKey)) || len(accessKey) > 512 || len(secretKey) > 512 ||
		strings.ContainsAny(accessKey, "\r\n\x00") || strings.ContainsAny(secretKey, "\r\n\x00") {
		return ErrProtectedInput
	}
	if accessKey == "" {
		return s.savePolicy(ctx, v, t.Schedule, t.Retention)
	}
	if needs && v.HasSecretKey {
		old, err := s.store.Load(ctx)
		if err != nil && !errors.Is(err, secret.ErrUndecryptable) {
			return errSettings
		}
		if err == nil && (old.Version != v.Version || hmac.Equal([]byte(old.SecretKey), []byte(secretKey))) {
			if old.Version != v.Version {
				return ErrStaleRevision
			}
			return ErrProtectedInput
		}
	}
	out := Settings{Endpoint: t.Endpoint, Bucket: t.Bucket, Region: t.Region, Prefix: t.Prefix, Recipient: t.Recipient,
		Schedule: t.Schedule, Retention: t.Retention, Version: v.Version, AccessKey: accessKey, SecretKey: secretKey}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s.probe(probeCtx, out.Destination()); err != nil {
		return err
	}
	if err := s.guarded(ctx, func(store Store) error {
		err := store.SaveAt(ctx, out)
		if err != nil && !errors.Is(err, ErrStaleRevision) && !errors.Is(err, ErrProtectedInput) {
			return errSettings
		}
		return err
	}); err != nil {
		return err
	}
	s.changed()
	return nil
}

func (s *Service) SetPolicy(ctx context.Context, expected, schedule string, retention int) error {
	return s.SettingsWriter(nil).SetPolicy(ctx, expected, schedule, retention)
}

func (s SettingsWriter) SetPolicy(ctx context.Context, expected, schedule string, retention int) error {
	release, err := s.claimRun()
	if err != nil {
		return err
	}
	defer release()
	v, err := s.readRevision(ctx, expected)
	if err != nil {
		return err
	}
	if !v.Ready() {
		return ErrNotConfigured
	}
	out, err := normalizePolicy(schedule, retention)
	if err != nil {
		return err
	}
	return s.savePolicy(ctx, v, out, retention)
}

func (s SettingsWriter) savePolicy(ctx context.Context, v Settings, schedule string, retention int) error {
	if v.Schedule == schedule && v.Retention == retention {
		return s.guarded(ctx, nil)
	}
	v.Schedule, v.Retention = schedule, retention
	if err := s.guarded(ctx, func(store Store) error { return store.SetPolicyAt(ctx, v) }); err != nil {
		return err
	}
	s.changed()
	return nil
}

func (s *Service) ChangeEnabled(ctx context.Context, expected string, on, confirmedPause bool) error {
	return s.SettingsWriter(nil).ChangeEnabled(ctx, expected, on, confirmedPause)
}

func (s SettingsWriter) ChangeEnabled(ctx context.Context, expected string, on, confirmedPause bool) error {
	release, err := s.claimRun()
	if err != nil {
		return err
	}
	defer release()
	v, err := s.readRevision(ctx, expected)
	if err != nil {
		return err
	}
	if !v.Ready() {
		return ErrNotConfigured
	}
	if v.Enabled == on {
		return s.guarded(ctx, nil)
	}
	if !on && !confirmedPause {
		return ErrConfirmation
	}
	if on {
		stored, err := s.store.Load(ctx)
		if errors.Is(err, secret.ErrUndecryptable) {
			return ErrProtectedInput
		}
		if err != nil {
			return err
		}
		if stored.Version != v.Version {
			return ErrStaleRevision
		}
		if stored.SecretKey == "" || stored.AccessKey == "" {
			return ErrProtectedInput
		}
	}
	if err := s.guarded(ctx, func(store Store) error { return store.SetEnabledAt(ctx, v.Version, on) }); err != nil {
		return err
	}
	s.changed()
	return nil
}
