package mcpsrv

func diagnosticTools() []toolRegistration {
	return []toolRegistration{
		{toolAppStatus, registerAppStatus},
		{toolAppLogs, registerAppLogs},
		{toolListEnv, registerListEnv},
		{toolDeployments, registerDeployments},
		{toolDeploymentStatus, registerDeploymentStatus},
	}
}
