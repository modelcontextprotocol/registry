-- Match the history page order so short pages need no full-history sort.
-- On busy installations prebuild this index CONCURRENTLY before upgrading.
SET LOCAL lock_timeout = '1s';
CREATE INDEX IF NOT EXISTS idx_servers_version_history
    ON servers (server_name, published_at DESC, version DESC) INCLUDE (status);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index
        WHERE indexrelid = 'idx_servers_version_history'::regclass
          AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'idx_servers_version_history is not valid; repair the concurrent build before retrying migration 035';
    END IF;
END
$$;
