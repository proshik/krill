package mcpsrv_test

import "testing"

func TestLogicalDBAPISchemas(t *testing.T) {
	checkToolSchemas(t, map[string][]string{
		"krill_list_databases":  {"environment"},
		"krill_get_database":    {"environment", "database_id"},
		"krill_database_stats":  {"environment", "database_id"},
		"krill_list_db_links":   {"app"},
		"krill_unlink_database": {"app", "link_id", "var", "field", "scheme", "kind", "target_id", "confirm"},
	})
}
