package client_test

import (
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/krillcli/client"
)

func TestLinkControlResponseTypesMatchTheServer(t *testing.T) {
	checkResponseTypes(t, []responsePair{
		{"LinkStatus", client.LinkStatus{}, api.LinkStatus{}},
		{"LinkCertificate", client.LinkCertificate{}, api.LinkCert{}},
		{"AppLinkStatus", client.AppLinkStatus{}, api.AppLinkStatus{}},
		{"LinkEgressResult", client.LinkEgressResult{}, api.EgressResult{}},
	})
}
