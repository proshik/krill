package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	db "github.com/proshik/krill/internal/database/gen"
)

const RuntimeBodyLimit = 64 << 10

type runtimeChange struct {
	expected  string
	save      func(context.Context, *db.Queries, db.Application) error
	placement *PlacementChange
}

// Do not let case folding, duplicate fields or null change a target or turn
// an omitted secret into a deletion. Decoder diagnostics may quote the input.
func exactObject(raw []byte, fields map[string]any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] == nil {
			return false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || string(value) == "null" || json.Unmarshal(value, fields[key]) != nil {
			return false
		}
		delete(fields, key)
	}
	_, err := d.Token()
	return err == nil && d.Decode(new(json.RawMessage)) == io.EOF
}

// encoding/json silently replaces an unpaired UTF-16 escape with U+FFFD.
// Check the original escapes, leaving a literal U+FFFD and escaped backslashes intact.
func validRuntimeUnicode(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw) || raw[i] != 'u' {
			continue
		}
		if i+5 > len(raw) {
			return false
		}
		unit, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if err != nil || unit >= 0xdc00 && unit <= 0xdfff {
			return false
		}
		i += 4
		if unit >= 0xd800 && unit <= 0xdbff {
			if i+7 > len(raw) || string(raw[i+1:i+3]) != `\u` {
				return false
			}
			low, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

func (s *Service) decodeRuntime(raw []byte, ref *string, section string) (runtimeChange, error) {
	var change runtimeChange
	bad := Invalid("invalid runtime settings request")
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) {
		return change, bad
	}
	fields := map[string]any{"expected_revision": &change.expected}
	if *ref == "" {
		fields["app"] = ref
	}
	var edits []json.RawMessage
	switch section {
	case "volumes":
		var v VolumeChange
		fields["action"], fields["name"], fields["owner"], fields["mount_path"] = &v.Action, &v.Name, &v.Owner, &v.MountPath
		change.save = func(ctx context.Context, q *db.Queries, a db.Application) error {
			return v.save(ctx, q, a, s.engine)
		}
	case "ports":
		var p PortChange
		fields["action"], fields["host_port"], fields["protocol"], fields["container_port"] = &p.Action, &p.HostPort, &p.Protocol, &p.ContainerPort
		change.save = p.save
	case "healthcheck":
		var h HealthChange
		fields["command"], fields["interval"], fields["timeout"], fields["start_period"], fields["retries"] = &h.Command, &h.Interval, &h.Timeout, &h.StartPeriod, &h.Retries
		change.save = h.save
	case "env-batch":
		fields["edits"] = &edits
	default:
		return change, bad
	}
	if !exactObject(raw, fields) || strings.TrimSpace(*ref) == "" || change.expected == "" {
		return change, bad
	}
	if section == "env-batch" {
		if len(edits) == 0 || len(edits) > 128 {
			return change, Invalid("expected 1 to 128 env edits")
		}
		batch := EnvBatch{Edits: make([]EnvEdit, len(edits))}
		seen := map[string]bool{}
		for i, raw := range edits {
			e := &batch.Edits[i]
			fields := map[string]any{"key": &e.Key, "remove": &e.Remove, "value": &e.Value}
			if !exactObject(raw, fields) || seen[e.Key] || !envKeyRe.MatchString(e.Key) || e.Remove != (e.Value == nil) || (!e.Remove && fields["remove"] == nil) {
				return change, Invalid("expected distinct keys with either a value or remove:true")
			}
			if e.Value != nil && strings.TrimSpace(*e.Value) != *e.Value {
				return change, Invalid("env values cannot have leading or trailing whitespace")
			}
			seen[e.Key] = true
		}
		change.save = batch.save
	}
	return change, nil
}
