-- One time only. Verify every writer is upgraded and legacy tokens have
-- expired before applying. Stop out-of-band imports during this operation.
\set ON_ERROR_STOP on
\if :{?apply}
\else
    \set apply 0
\endif
BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL lock_timeout = '1s';
SET LOCAL statement_timeout = '3s';
SET LOCAL idle_in_transaction_session_timeout = '5s';

-- Wait for in-flight GitHub writes. Later ones queue on this row and
-- observe enforcement after commit. Scan using a NEW statement snapshot.
DELETE FROM github_namespace_rollout RETURNING pending \gset
INSERT INTO github_namespace_owners (namespace)
SELECT DISTINCT lower(split_part(server_name, '/', 1))
FROM servers
WHERE lower(split_part(server_name, '/', 1)) ~ '^io[.]github[.][a-z0-9-]+$';

\if :apply
    COMMIT;
\else
    ROLLBACK;
\endif
