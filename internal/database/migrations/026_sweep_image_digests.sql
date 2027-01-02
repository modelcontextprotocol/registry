-- Only the rolling snapshot needs the complete OCI tag baseline. Retain
-- differences, never the entire image index, in moderation_runs.
ALTER TABLE sweep_preview ADD COLUMN image_digests jsonb;
