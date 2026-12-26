-- Restrict reviewed logins once. Deferred names keep their current grants.
-- Cover every pending reservation after activation. Default to rollback.
\set ON_ERROR_STOP on
\if :{?apply}
\else
  \set apply 0
\endif
-- Recheck live listings with a fresh snapshot after acquiring the lock.
BEGIN ISOLATION LEVEL READ COMMITTED;
CREATE TEMP TABLE snapshot (
    namespace text PRIMARY KEY,
    decision text NOT NULL CHECK (decision IN ('match', 'review', 'defer')),
    login_id bigint UNIQUE CHECK (login_id > 0),
    observed_at timestamptz NOT NULL,
    evidence text NOT NULL CHECK (btrim(evidence) <> ''),
    CHECK ((decision = 'match') = (login_id IS NOT NULL))
) ON COMMIT DROP;
\copy snapshot FROM 'reviewed-cutover.csv' WITH (FORMAT csv, HEADER MATCH)

-- Every still-unprocessed legacy name needs an explicit decision.
-- Defer leaves existing permissions unchanged and never records an ID.
-- Exact replays are safe. Omit previously processed names in later rounds.
ANALYZE snapshot;
SET LOCAL lock_timeout = '1s';
SET LOCAL statement_timeout = '3s';
SET LOCAL idle_in_transaction_session_timeout = '5s';
LOCK TABLE github_namespace_owners IN SHARE ROW EXCLUSIVE MODE;
DO $$
DECLARE
    problem text;
BEGIN
    IF EXISTS (SELECT 1 FROM github_namespace_rollout) THEN
        RAISE EXCEPTION 'Activate GitHub namespace protection before reviewing reservations';
    END IF;
    -- Non-strict SELECT INTO keeps one example. Avoid LIMIT 1 here so the
    -- planner accounts for checking every row when no conflicts exist.
    SELECT namespace INTO problem FROM snapshot
    WHERE observed_at NOT BETWEEN now() - interval '24 hours' AND now();
    IF FOUND THEN
        RAISE EXCEPTION 'Stale or future observation for %', problem;
    END IF;

    SELECT s.namespace INTO problem FROM snapshot s LEFT JOIN github_namespace_owners o USING (namespace)
    WHERE o.namespace IS NULL OR o.owner_id IS NOT NULL;
    IF FOUND THEN
        RAISE EXCEPTION 'Unknown or verified namespace %', problem;
    END IF;

    SELECT o.namespace INTO problem FROM github_namespace_owners o LEFT JOIN snapshot s USING (namespace)
    WHERE o.owner_id IS NULL AND o.cutover_at IS NULL AND s.namespace IS NULL;
    IF FOUND THEN
        RAISE EXCEPTION 'Missing pending namespace %', problem;
    END IF;

    SELECT o.namespace INTO problem FROM github_namespace_owners o JOIN snapshot s USING (namespace)
    WHERE o.cutover_at IS NOT NULL AND
          (s.decision = 'defer' OR (o.cutover_id, o.cutover_at)
           IS DISTINCT FROM (s.login_id, s.observed_at));
    IF FOUND THEN
        RAISE EXCEPTION 'Existing cutover differs for %. Use verified recovery', problem;
    END IF;

    -- Publishers stay online. Recheck changes since observation before
    -- restricting a grant. A replay must not re-evaluate completed names.
    SELECT s.namespace INTO problem FROM snapshot s JOIN github_namespace_owners o USING (namespace)
    JOIN servers v ON lower(split_part(v.server_name, '/', 1)) = s.namespace
    WHERE s.decision = 'match' AND o.cutover_at IS NULL
      AND (v.updated_at > s.observed_at OR v.moderation_hold)
    UNION ALL
    SELECT s.namespace FROM snapshot s JOIN github_namespace_owners o USING (namespace)
    JOIN blocked_namespaces b USING (namespace)
    WHERE s.decision = 'match' AND o.cutover_at IS NULL;
    IF FOUND THEN
        RAISE EXCEPTION 'Changed, held or blocked namespace %. Refresh or defer before matching', problem;
    END IF;

    -- A rename can put the same ID in two batches. Require separate review.
    SELECT s.namespace INTO problem FROM snapshot s JOIN github_namespace_owners o USING (namespace)
    JOIN github_namespace_owners used ON coalesce(used.owner_id, used.cutover_id) = s.login_id
    WHERE s.decision = 'match' AND o.cutover_at IS NULL;
    IF FOUND THEN
        RAISE EXCEPTION 'ID already associated with another name. Review the move for %', problem;
    END IF;
END $$;

SELECT decision, count(*) FROM snapshot GROUP BY decision ORDER BY decision;
UPDATE github_namespace_owners o
SET cutover_id = s.login_id, cutover_at = s.observed_at
FROM snapshot s
WHERE s.decision <> 'defer' AND o.namespace = s.namespace AND o.owner_id IS NULL AND o.cutover_at IS NULL;
\if :apply
    COMMIT;
\else
    ROLLBACK;
\endif
