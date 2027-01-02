-- Publisher history is a projection. Never fall back to private reason/detail.
SET LOCAL lock_timeout = '1s';
ALTER TABLE moderation_history
    ADD COLUMN publisher_change jsonb,
    ADD COLUMN requested_revision timestamptz,
    ADD COLUMN recheck_action_id bigint REFERENCES moderation_actions(id);
CREATE INDEX publisher_events ON moderation_history(target,id DESC) WHERE version <> '';
CREATE UNIQUE INDEX publisher_request_once ON moderation_history(target,version,requested_revision)
    WHERE requested_revision IS NOT NULL;
CREATE UNIQUE INDEX publisher_recheck_once ON moderation_history(recheck_action_id)
    WHERE recheck_action_id IS NOT NULL;
CREATE INDEX publisher_current_action ON moderation_actions
    ((previous_listing->'server'->>'name'),(previous_listing->'server'->>'version'),written_at)
    WHERE undone_at IS NULL AND rule IN ('broken','image-hold');

-- Compare the actual old and new coordinates, including URL changes on the
-- same host. Keep only a host and array position for URL-based references.
CREATE FUNCTION moderation_refs(doc jsonb) RETURNS TABLE(coord jsonb, label text)
LANGUAGE sql IMMUTABLE AS $$
    WITH refs AS (
        SELECT 'packages['||(n-1)||']' AS location, p->>'registryType' AS kind,
               p->>'identifier' AS ref, p->>'version' AS pin, p->>'registryBaseUrl' AS base
        FROM jsonb_array_elements(CASE WHEN jsonb_typeof(doc->'packages')='array' THEN doc->'packages' END)
          WITH ORDINALITY AS a(p,n)
        UNION ALL
        SELECT 'remotes['||(n-1)||']', 'remote', r->>'url', NULL, NULL
        FROM jsonb_array_elements(CASE WHEN jsonb_typeof(doc->'remotes')='array' THEN doc->'remotes' END)
          WITH ORDINALITY AS a(r,n)
        UNION ALL SELECT 'websiteUrl','website',doc->>'websiteUrl',NULL,NULL
        UNION ALL SELECT 'repository','repository',doc->'repository'->>'url',NULL,NULL
    )
    SELECT jsonb_build_array(kind,ref,pin,base),
        location||' '||CASE
          WHEN kind IN ('npm','pypi','nuget','cargo','oci') AND ref ~ '^[@a-zA-Z0-9._:/+-]+$'
            AND ref NOT LIKE '%://%' AND coalesce(pin,'') ~ '^[a-zA-Z0-9._+-]*$'
            THEN kind||' '||left(ref,512)||coalesce('@'||nullif(left(pin,128),''),'')
          ELSE coalesce(left(substring(ref from '^https?://([a-zA-Z0-9.-]+)(?:[/?#]|$)'),253), '[redacted]')
        END FROM refs WHERE ref <> ''
$$;

CREATE FUNCTION moderation_diff(a jsonb,b jsonb) RETURNS jsonb
LANGUAGE sql IMMUTABLE AS $$
    WITH original AS (
        SELECT coord, label, row_number() OVER (PARTITION BY coord ORDER BY label) AS occurrence
        FROM moderation_refs(a)
    ), remaining AS (
        SELECT coord, count(*) AS copies FROM moderation_refs(b) GROUP BY coord
    )
    SELECT jsonb_agg(label ORDER BY label)
    FROM original LEFT JOIN remaining USING (coord)
    WHERE occurrence > coalesce(copies,0)
$$;

CREATE OR REPLACE FUNCTION record_moderation_change() RETURNS trigger LANGUAGE plpgsql AS $$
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
    INSERT INTO moderation_history(actor, action, target, version, reason, detail, publisher_change)
    VALUES (event->>'actor', operation, NEW.server_name, NEW.version, event->>'reason',
            coalesce(nullif(event->'detail', 'null'), jsonb_build_object('status', NEW.status)),
            jsonb_strip_nulls(jsonb_build_object(
                'rule', event->>'rule', 'status', NEW.status,
                'message', CASE WHEN event->>'action'='status' THEN NEW.status_message ELSE event->>'publisherMessage' END,
                'affected', CASE WHEN operation='takedown' THEN moderation_diff(NEW.value,'{}') END,
                'removed', CASE WHEN OLD.value IS DISTINCT FROM NEW.value THEN moderation_diff(OLD.value,NEW.value) END,
                'added', CASE WHEN OLD.value IS DISTINCT FROM NEW.value THEN moderation_diff(NEW.value,OLD.value) END
            )));
    RETURN NULL;
END;
$$;
