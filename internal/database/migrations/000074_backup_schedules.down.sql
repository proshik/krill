DROP VIEW backup_schedule_settings;
DROP VIEW backup_schedule_sources;
DROP TABLE backup_schedule_previews;
ALTER TABLE bucket_backups DROP COLUMN requested_prefix, DROP COLUMN schedule_generation;
ALTER TABLE volume_backups DROP COLUMN requested_prefix, DROP COLUMN schedule_generation;
ALTER TABLE backups DROP COLUMN requested_prefix, DROP COLUMN schedule_generation;
