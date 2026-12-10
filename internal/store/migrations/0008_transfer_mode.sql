-- v0.3 item 2: archive transfers. transfer_mode is auto (archive when the
-- upload count reaches transfer.archive_threshold), files (never) or
-- archive (always). The archive_probe_* columns cache whether the server
-- can extract archives, for the user@host:port it was checked against.

ALTER TABLE servers ADD COLUMN transfer_mode TEXT NOT NULL DEFAULT 'auto';
ALTER TABLE servers ADD COLUMN archive_probe_target TEXT NOT NULL DEFAULT '';
ALTER TABLE servers ADD COLUMN archive_probe_ok INTEGER NOT NULL DEFAULT 0;
ALTER TABLE servers ADD COLUMN archive_probe_detail TEXT NOT NULL DEFAULT '';
ALTER TABLE servers ADD COLUMN archive_probe_at TEXT;
