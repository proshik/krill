-- Existing domains and writes from older binaries keep serving directly.
ALTER TABLE domains ADD COLUMN via_relay BOOLEAN NOT NULL DEFAULT false;
