package mcpsrv

func workspaceTools() []toolRegistration {
	return []toolRegistration{
		{toolWhoami, registerWhoami},
		{toolListApps, registerListApps},
	}
}
