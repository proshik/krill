package api

import (
	"strings"
	"testing"
)

func TestBackupSchedulePreviewInputRequiresExactJSON(t *testing.T) {
	const valid = `{"action":"create","kind":"database","source_id":2,"destination_id":3,"prefix":"","retention":7,"cron":"15 4 * * 1"}`
	input, err := DecodeBackupScheduleInput([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if cron, err := input.schedule(); err != nil || cron != "15 4 * * 1" || input.Prefix == nil || *input.Prefix != "" {
		t.Fatalf("explicit root prefix and custom cron: cron=%q err=%v", cron, err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"duplicate", `"retention":7`, `"retention":7,"retention":8`},
		{"null", `"prefix":""`, `"prefix":null`},
		{"wrong casing", `"source_id"`, `"Source_ID"`},
		{"fractional number", `"retention":7`, `"retention":7.0`},
		{"unknown field", `"retention":7`, `"retention":7,"description":"weekly"`},
		{"both schedule forms", `"retention":7`, `"retention":7,"preset":"weekly"`},
		{"unpaired unicode", `"prefix":""`, `"prefix":"\ud800"`},
		{"trailing value", `1"}`, `1"} {}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeBackupScheduleInput([]byte(strings.Replace(valid, tc.from, tc.to, 1))); err == nil {
				t.Fatal("malformed preview accepted")
			}
		})
	}
}
