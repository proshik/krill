package mcpsrv_test

import "testing"

func TestLinkInventorySchema(t *testing.T) {
	checkToolSchemas(t, map[string][]string{"krill_link_inventory": {}})
}
