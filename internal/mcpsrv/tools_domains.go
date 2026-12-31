package mcpsrv

func domainTools() []toolRegistration {
	return []toolRegistration{
		{toolDomainStatus, registerDomainStatus},
		{toolDomainSettings, registerDomainSettings},
		{toolSetDomain, registerSetDomain},
		{toolDomainPaths, registerDomainPaths},
		{toolSetDomainPaths, registerSetDomainPaths},
		{toolDetachDomain, registerDetachDomain},
	}
}
