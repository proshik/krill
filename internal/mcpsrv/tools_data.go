package mcpsrv

func provisionTools() []toolRegistration {
	return []toolRegistration{
		{toolCreateDatabase, registerCreateDatabase},
		{toolCreateApp, registerCreateApp},
		{toolAddDomain, registerAddDomain},
		{toolLinkDatabase, registerLinkDatabase},
	}
}
