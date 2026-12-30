package mcpsrv

func provisionTools() []toolRegistration {
	return append([]toolRegistration{
		{toolCreateDatabase, registerCreateDatabase},
		{toolCreateApp, registerCreateApp},
		{toolAddDomain, registerAddDomain},
		{toolLinkDatabase, registerLinkDatabase},
		databaseTool[databaseEnvArgs]("krill_list_databases", "List logical PostgreSQL databases in project/environment, including unlinked ones, servers and consumers. No credentials.", listDatabases),
		databaseTool[databaseArgs]("krill_get_database", "Show a logical database and consumers within project/environment. No credentials or live statistics.", getDatabase),
		databaseTool[databaseArgs]("krill_database_stats", "Read PostgreSQL server budget, connections and held advisory lock counts for one database. Live operator only. Unavailable is not zero.", databaseStats),
		databaseTool[appRefArgs]("krill_list_db_links", "List exact saved database and server bindings for an app without values. Excludes buckets.", listDBLinks),
		databaseTool[unlinkArgs](toolUnlinkDatabase, "Operator only. After explicit user confirmation, copy link_id, var, field, scheme, kind and target_id from krill_list_db_links and set confirm:true. Removes only that saved binding. No deploy or database deletion. Never retry automatically.", unlinkDatabase),
	}, dbInstanceTools()...)
}
