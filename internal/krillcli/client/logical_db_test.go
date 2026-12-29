package client_test

import (
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/krillcli/client"
)

func TestLogicalDBAPIResponseTypes(t *testing.T) {
	checkResponseTypes(t, []responsePair{
		{"LogicalDatabase", client.LogicalDatabase{}, api.LogicalDatabase{}},
		{"DBLink", client.DBLink{}, api.DBLink{}},
		{"Unlinked", client.Unlinked{}, api.Unlinked{}},
		{"DatabaseStats", client.DatabaseStats{}, dbservice.ConnStats{}},
	})
}
