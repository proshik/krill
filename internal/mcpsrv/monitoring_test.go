package mcpsrv_test

import "testing"

func TestMonitoringToolSchema(t *testing.T) {
	checkToolSchemas(t, map[string][]string{"krill_monitoring": {"range"}})
}
