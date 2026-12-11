-- One checkpoint per registry database, written after the final batch of a report.
CREATE TABLE sweep_import_progress (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    through_time timestamptz NOT NULL
);

CREATE TABLE sweep_findings (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    identity_hash text NOT NULL UNIQUE,
    evidence jsonb NOT NULL,
    first_seen timestamptz NOT NULL,
    last_seen timestamptz NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    reviewed boolean NOT NULL DEFAULT false
);

CREATE TABLE moderation_history (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    actor text NOT NULL,
    action text NOT NULL,
    target text NOT NULL,
    version text NOT NULL DEFAULT '',
    reason text NOT NULL DEFAULT '',
    detail jsonb,
    finding_id bigint REFERENCES sweep_findings(id)
);

-- Only authenticated moderator requests set these transaction-local values.
-- Record each version actually changed, including individual rows of a bulk takedown.
CREATE FUNCTION record_moderation_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    event jsonb := current_setting('registry.moderation', true)::jsonb;
    operation text := event->>'action';
BEGIN
    IF operation = 'status' THEN
        IF (OLD.status, OLD.moderation_hold, OLD.status_message) IS NOT DISTINCT FROM
           (NEW.status, NEW.moderation_hold, NEW.status_message) THEN
            RETURN NULL;
        END IF;
        operation := CASE
            WHEN NEW.moderation_hold AND NOT OLD.moderation_hold THEN 'takedown'
            WHEN NEW.status <> 'deleted' AND OLD.status = 'deleted' THEN 'restore'
            ELSE 'status'
        END;
    END IF;
    INSERT INTO moderation_history(actor, action, target, version, reason, detail)
    VALUES (event->>'actor', operation, NEW.server_name, NEW.version, event->>'reason',
            coalesce(nullif(event->'detail', 'null'), jsonb_build_object('status', NEW.status)));
    RETURN NULL;
END;
$$;

CREATE TRIGGER record_moderation_change
AFTER UPDATE OF value, status, status_message, moderation_hold ON servers
FOR EACH ROW WHEN (nullif(current_setting('registry.moderation', true), '') IS NOT NULL)
EXECUTE FUNCTION record_moderation_change();
