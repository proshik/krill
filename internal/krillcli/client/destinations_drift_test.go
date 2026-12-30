package client_test

import (
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/krillcli/client"
)

func TestDestinationResponseTypesMatchTheServer(t *testing.T) {
	checkResponseTypes(t, []responsePair{
		{"DestinationView", client.DestinationView{}, api.DestinationView{}},
		{"DestinationPreview", client.DestinationPreview{}, api.DestinationPreview{}},
		{"DestinationCreated", client.DestinationCreated{}, api.DestinationCreated{}},
		{"DestinationDeleted", client.DestinationDeleted{}, api.DestinationDeleted{}},
	})
}
