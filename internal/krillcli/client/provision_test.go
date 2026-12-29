package client_test

import (
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/krillcli/client"
)

func TestProvisionTypesMatchTheServer(t *testing.T) {
	checkResponseTypes(t, []responsePair{
		{"CreateDatabaseInput", client.CreateDatabaseInput{}, api.CreateDatabaseInput{}},
		{"DatabaseResult", client.DatabaseResult{}, api.DatabaseResult{}},
		{"CreateAppInput", client.CreateAppInput{}, api.CreateAppInput{}},
		{"AppResult", client.AppResult{}, api.AppResult{}},
		{"DomainInput", client.DomainInput{}, api.DomainInput{}},
		{"DomainResult", client.DomainResult{}, api.DomainResult{}},
		{"LinkDatabaseInput", client.LinkDatabaseInput{}, api.LinkDatabaseInput{}},
		{"LinkResult", client.LinkResult{}, api.LinkResult{}},
	})
}
