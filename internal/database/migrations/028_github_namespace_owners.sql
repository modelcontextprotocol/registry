-- A NULL owner reserves a legacy namespace. A separate cutover observation
-- can restrict the existing grant without attesting to the original publisher.
CREATE TABLE github_namespace_owners (
    namespace text PRIMARY KEY CHECK (namespace ~ '^io[.]github[.][a-z0-9-]+$'),
    owner_id bigint CHECK (owner_id > 0),
    cutover_id bigint CHECK (cutover_id > 0),
    cutover_at timestamptz,
    CHECK (cutover_id IS NULL OR cutover_at IS NOT NULL)
);

-- Existing installations may still have old writers. Keep their normal
-- grants until the operator drains those writers and runs activation.
-- An empty install has no legacy publishers and starts enforcing directly.
CREATE TABLE github_namespace_rollout (
    pending boolean PRIMARY KEY DEFAULT true CHECK (pending)
);
INSERT INTO github_namespace_rollout SELECT true WHERE EXISTS (SELECT 1 FROM servers);
