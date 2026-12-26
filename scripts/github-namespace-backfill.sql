-- Run with psql -X -f from the directory containing the reviewed CSV.
-- Dry run by default. Only -v apply=1 enables updates.
\set ON_ERROR_STOP on
\if :{?apply}
\else
  \set apply 0
\endif
BEGIN ISOLATION LEVEL READ COMMITTED;
CREATE TEMP TABLE reviewed (
    namespace text PRIMARY KEY CHECK (namespace ~ '^io[.]github[.][a-z0-9-]+$'),
    owner_id bigint NOT NULL CHECK (owner_id > 0),
    evidence text NOT NULL CHECK (btrim(evidence) <> '')
) ON COMMIT DROP;
\copy reviewed(namespace, owner_id, evidence) FROM 'verified-owners.csv' WITH (FORMAT csv, HEADER MATCH)
SET LOCAL lock_timeout = '1s';
SET LOCAL statement_timeout = '3s';
SET LOCAL idle_in_transaction_session_timeout = '5s';

-- Only reserved legacy rows can transition to verified. Lock the reviewed
-- subset on apply so checks and changes agree even with concurrent reviews.
\if :apply
    SELECT o.namespace FROM github_namespace_owners o JOIN reviewed USING (namespace)
    ORDER BY o.namespace FOR UPDATE OF o;
\endif

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM reviewed LEFT JOIN github_namespace_owners o USING(namespace)
               WHERE o.namespace IS NULL) THEN
        RAISE EXCEPTION 'Unknown namespace in reviewed CSV';
    END IF;
    IF EXISTS (SELECT 1 FROM reviewed r JOIN github_namespace_owners o USING(namespace)
               WHERE r.owner_id <> coalesce(o.owner_id, o.cutover_id)) THEN
        RAISE EXCEPTION 'Reviewed ID conflicts with the existing ID. Use single-name recovery';
    END IF;
END $$;

SELECT o.namespace, CASE WHEN o.owner_id IS NOT NULL THEN 'already bound'
                         ELSE 'ready' END AS disposition
FROM github_namespace_owners o JOIN reviewed USING(namespace)
ORDER BY 2, 1;

\if :apply
    UPDATE github_namespace_owners o SET owner_id = r.owner_id
    FROM reviewed r WHERE o.namespace = r.namespace AND o.owner_id IS NULL;
    COMMIT;
\else
    ROLLBACK;
\endif
