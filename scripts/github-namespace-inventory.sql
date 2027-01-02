-- Run on the primary with psql. Include withdrawn and deprecated listings.
-- Before migration 028 the rollout and reservation tables do not exist.
\set ON_ERROR_STOP on
BEGIN READ ONLY;
SELECT to_regclass('github_namespace_rollout') IS NOT NULL AS has_rollout \gset
SELECT lower(split_part(server_name, '/', 1)) AS namespace,
       count(DISTINCT split_part(server_name, '/', 1)) AS case_variants,
       min(split_part(server_name, '/', 1)) AS recorded_spelling,
       bool_or(moderation_hold) AS has_holds,
       min(published_at) AS first_published_at,
       max(published_at) AS last_published_at,
       count(DISTINCT server_name) AS servers,
       count(*) AS versions,
       bool_and(status = 'deleted') AS all_withdrawn
FROM servers
WHERE lower(split_part(server_name, '/', 1)) ~ '^io[.]github[.][a-z0-9-]+$'
\if :has_rollout
  -- Inventory all eligible names until activation, then only pending reservations.
  AND (EXISTS (SELECT 1 FROM github_namespace_rollout)
       OR lower(split_part(server_name, '/', 1)) IN (
           SELECT namespace FROM github_namespace_owners
           WHERE owner_id IS NULL AND cutover_at IS NULL
       ))
\endif
GROUP BY 1
ORDER BY 1;
COMMIT;
