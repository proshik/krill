package mcpsrv_test

import "testing"

func TestLinkToolSchemas(t *testing.T) {
	checkToolSchemas(t, map[string][]string{
		"krill_link_remove_peer":      {"name"},
		"krill_link_unpair":           {},
		"krill_link_pairing_code":     {"peer_name"},
		"krill_link_pair":             {"code"},
		"krill_link_set_destinations": {"destinations"},
		"krill_link_set_org_grants":   {"orgs"},
		"krill_link_status":           {},
		"krill_link_ingress_status":   {},
		"krill_link_set_role":         {"role", "link_host"},
		"krill_app_link":              {"app"},
		"krill_app_set_egress":        {"app", "destinations"},
	})
}
