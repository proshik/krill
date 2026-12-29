package client_test

import (
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/selfupdate"
)

func TestOperatorResponseTypesMatchTheServer(t *testing.T) {
	checkResponseTypes(t, []responsePair{
		{"StateBackupOverview", client.StateBackupOverview{}, api.StateBackupOverview{}},
		{"StateBackupResult", client.StateBackupResult{}, api.StateBackupResult{}},
		{"UpdateStatus", client.UpdateStatus{}, api.UpdateStatus{}},
		{"UpdateOperation", client.UpdateOperation{}, selfupdate.Operation{}},
	})
}
