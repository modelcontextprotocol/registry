-- Only for an approved single-name transfer. Never follow a login change
-- automatically. For a reservation without an ID, use the backfill script.
\set ON_ERROR_STOP on
\if :{?apply}
\else
  \set apply 0
\endif
BEGIN ISOLATION LEVEL READ COMMITTED;
CREATE TEMP TABLE transfer (
    namespace text PRIMARY KEY,
    expected_id bigint NOT NULL CHECK (expected_id > 0),
    new_id bigint NOT NULL CHECK (new_id > 0 AND new_id <> expected_id),
    evidence text NOT NULL CHECK (btrim(evidence) <> '')
) ON COMMIT DROP;
\copy transfer FROM 'approved-transfer.csv' WITH (FORMAT csv, HEADER MATCH)
SET LOCAL lock_timeout = '1s';
SET LOCAL statement_timeout = '3s';
SET LOCAL idle_in_transaction_session_timeout = '5s';

DO $$
BEGIN
    IF (SELECT count(*) FROM transfer) <> 1 THEN
        RAISE EXCEPTION 'Expected one approved transfer';
    END IF;
    UPDATE github_namespace_owners o SET owner_id = t.new_id
    FROM transfer t WHERE o.namespace = t.namespace
      AND coalesce(o.owner_id, o.cutover_id) = t.expected_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Namespace missing or ID changed. Recheck approval';
    END IF;
END $$;
SELECT namespace, expected_id, new_id FROM transfer;
\if :apply
    COMMIT;
\else
    ROLLBACK;
\endif
