package cli

import "github.com/spf13/cobra"

func addConfigCommands(root *cobra.Command) {
	root.AddCommand(dbInstanceCommands()...)
	root.AddCommand(newConfigCmd(),
		logicalDBCommand("databases PROJECT/ENV", "List logical databases, servers and consumers", 1),
		logicalDBCommand("database PROJECT/ENV ID", "Show one logical database and its consumers", 2),
		logicalDBCommand("database-stats PROJECT/ENV ID", "Read PostgreSQL connection budget and held locks (operator)", 2),
		logicalDBCommand("db-links APP", "List saved database and server bindings without values", 1),
		logicalDBCommand("unlink-database APP", "Remove a saved binding (operator; JSON stdin: link_id, var, field, scheme, kind, target_id, confirm:true; no deploy)", 1),
	)
}

func addEnvCommands(root *cobra.Command) {
	root.AddCommand(newEnvCmd())
}
