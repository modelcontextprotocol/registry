-- A latest-only update must be visible to incremental readers, but it does
-- not invalidate undo of a moderation action. NULL means updated_at is
-- already the content revision. No existing records need a backfill.
SET LOCAL lock_timeout = '2s';
ALTER TABLE servers ADD COLUMN content_updated_at timestamptz;

-- Maintain this invariant for all writers, including older replicas during
-- a rolling upgrade. Only a change confined to the latest flag can retain
-- the previous revision. A subsequent edit or status change clears it.
CREATE FUNCTION preserve_content_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- NOW() is constant within a transaction. Check edits even when the
    -- timestamp did not advance after an earlier flag change.
    IF (NEW.status, NEW.status_message, NEW.moderation_hold, NEW.value)
       IS DISTINCT FROM
       (OLD.status, OLD.status_message, OLD.moderation_hold, OLD.value) THEN
        NEW.content_updated_at := NULL;
    ELSIF NEW.is_latest IS DISTINCT FROM OLD.is_latest THEN
        NEW.content_updated_at := COALESCE(OLD.content_updated_at, OLD.updated_at);
    ELSIF NEW.updated_at IS DISTINCT FROM OLD.updated_at THEN
        NEW.content_updated_at := NULL;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER preserve_content_revision
BEFORE UPDATE OF updated_at, value, status, status_message, moderation_hold ON servers
FOR EACH ROW WHEN (OLD.content_updated_at IS NOT NULL OR NEW.updated_at IS DISTINCT FROM OLD.updated_at)
EXECUTE FUNCTION preserve_content_revision();
