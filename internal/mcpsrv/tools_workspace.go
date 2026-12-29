package mcpsrv

func workspaceTools() []toolRegistration {
	return append([]toolRegistration{
		{toolWhoami, registerWhoami},
		{toolListApps, registerListApps},
	}, systemTools()...)
}
