package mcpsrv

func backupTools() []toolRegistration {
	return append([]toolRegistration{
		{toolListBackups, registerListBackups},
		{toolBackupNow, registerBackupNow},
		{"krill_list_backup_destinations", registerDestinationList},
		{"krill_get_backup_destination", registerDestinationGet},
		{"krill_preview_backup_destination", registerDestinationPreview},
		{"krill_delete_backup_destination", registerDestinationDelete},
	}, backupScheduleTools()...)
}
