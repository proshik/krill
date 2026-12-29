package mcpsrv

func backupTools() []toolRegistration {
	return []toolRegistration{
		{toolListBackups, registerListBackups},
		{toolBackupNow, registerBackupNow},
	}
}
