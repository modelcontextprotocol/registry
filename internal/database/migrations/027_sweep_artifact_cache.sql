-- Rolling, bounded hints for the next signed job only.
ALTER TABLE sweep_preview ADD COLUMN artifact_cache jsonb;
