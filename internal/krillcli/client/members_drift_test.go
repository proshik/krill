package client_test

import (
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/krillcli/client"
)

func TestMemberResponseTypesMatchTheServer(t *testing.T) {
	checkResponseTypes(t, []responsePair{
		{"MemberPage", client.MemberPage{}, api.MemberPage{}},
		{"MemberReceipt", client.MemberReceipt{}, api.MemberReceipt{}},
	})
}
