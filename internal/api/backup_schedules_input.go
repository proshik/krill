package api

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/proshik/krill/internal/backup"
)

const BackupScheduleMaxBody = 8192

var scheduleToken = regexp.MustCompile(`^[0-9a-f]{32}$`)

func ValidBackupKind(kind string) bool {
	return kind == BackupDatabase || kind == BackupVolume || kind == BackupBucket
}

type BackupScheduleInput struct {
	Action           string  `json:"action"`
	Kind             string  `json:"kind"`
	ID               int64   `json:"id,omitempty"`
	SourceID         int64   `json:"source_id,omitempty"`
	DestinationID    int64   `json:"destination_id,omitempty"`
	Prefix           *string `json:"prefix,omitempty"`
	Retention        int32   `json:"retention,omitempty"`
	Preset           *string `json:"preset,omitempty"`
	Cron             *string `json:"cron,omitempty"`
	Enabled          *bool   `json:"enabled,omitempty"`
	ExpectedRevision string  `json:"expected_revision,omitempty"`
}

type BackupScheduleApply struct {
	OperationID  string `json:"operation_id"`
	Confirmation string `json:"confirmation"`
	PolicyHash   string `json:"policy_hash"`
	ConfirmID    int64  `json:"confirm_id,omitempty"`
}

func DecodeBackupScheduleInput(raw []byte) (BackupScheduleInput, error) {
	var in BackupScheduleInput
	var keys map[string]json.RawMessage
	if len(raw) > BackupScheduleMaxBody || !validRuntimeUnicode(raw) || json.Unmarshal(raw, &keys) != nil {
		return in, invalidSchedule()
	}
	fields := map[string]any{"action": &in.Action, "kind": &in.Kind}
	var action string
	_ = json.Unmarshal(keys["action"], &action)
	switch action {
	case "create":
		fields["source_id"] = &in.SourceID
		fields["destination_id"] = &in.DestinationID
		fields["prefix"] = &in.Prefix
		fields["retention"] = &in.Retention
		if _, ok := keys["preset"]; ok {
			fields["preset"] = &in.Preset
		} else {
			fields["cron"] = &in.Cron
		}
	case "enabled", "delete":
		fields["id"] = &in.ID
		fields["expected_revision"] = &in.ExpectedRevision
		if action == "enabled" {
			fields["enabled"] = &in.Enabled
		}
	default:
		return in, invalidSchedule()
	}
	if len(fields) != len(keys) || !exactObject(raw, fields) {
		return in, invalidSchedule()
	}
	return in, nil
}

func DecodeBackupScheduleApply(raw []byte, deleteSchedule bool, target *BackupScheduleRef) (BackupScheduleApply, error) {
	var in BackupScheduleApply
	fields := map[string]any{"operation_id": &in.OperationID, "confirmation": &in.Confirmation, "policy_hash": &in.PolicyHash}
	if deleteSchedule {
		fields["confirm_id"] = &in.ConfirmID
	}
	if target != nil {
		fields["kind"] = &target.Kind
		fields["id"] = &target.ID
	}
	if len(raw) > BackupScheduleMaxBody || !validRuntimeUnicode(raw) || !exactObject(raw, fields) ||
		!scheduleToken.MatchString(in.OperationID) || !scheduleToken.MatchString(in.Confirmation) || deleteSchedule && in.ConfirmID < 1 {
		return in, invalidSchedule()
	}
	return in, nil
}

func (in BackupScheduleInput) schedule() (string, error) {
	if in.SourceID < 1 || in.DestinationID < 1 || in.Prefix == nil || !backup.ValidSchedulePrefix(*in.Prefix) || in.Retention < 1 || in.Retention > 1000 || (in.Preset == nil) == (in.Cron == nil) {
		return "", invalidSchedule()
	}
	preset, expression := "custom", ""
	if in.Preset != nil {
		preset = *in.Preset
		if preset == "" || preset == "custom" {
			return "", invalidSchedule()
		}
	} else {
		expression = *in.Cron
		if len(expression) > 256 || strings.TrimSpace(expression) != expression || strings.ContainsAny(expression, "\x00\r\n\t") {
			return "", invalidSchedule()
		}
	}
	cron, err := backup.CronForPreset(preset, expression)
	if err != nil {
		return "", invalidSchedule()
	}
	return cron, nil
}

func DecodeBackupScheduleRef(raw []byte) (BackupScheduleRef, error) {
	var ref BackupScheduleRef
	if len(raw) > BackupScheduleMaxBody || !validRuntimeUnicode(raw) || !exactObject(raw, map[string]any{"kind": &ref.Kind, "id": &ref.ID}) || !ValidBackupKind(ref.Kind) || ref.ID < 1 {
		return ref, invalidSchedule()
	}
	return ref, nil
}

func DecodeBackupScheduleOperation(raw []byte) (string, error) {
	var id string
	if len(raw) > BackupScheduleMaxBody || !validRuntimeUnicode(raw) || !exactObject(raw, map[string]any{"operation_id": &id}) || !scheduleToken.MatchString(id) {
		return "", invalidSchedule()
	}
	return id, nil
}

func invalidSchedule() error { return Invalid("invalid_backup_schedule") }
