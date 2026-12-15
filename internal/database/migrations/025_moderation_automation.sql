-- No enforcement on upgrade. Each signed report captures a policy revision.
CREATE TABLE moderation_policy (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    revision bigint NOT NULL DEFAULT 1,
    rules jsonb NOT NULL DEFAULT '{}',
    changed_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
INSERT INTO moderation_policy DEFAULT VALUES;

-- Keep verified reports independently of the rolling comparison snapshot.
CREATE TABLE moderation_runs (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    observed_at text NOT NULL UNIQUE,
    plan jsonb NOT NULL
);

-- Before-images are private to the undo transaction.
CREATE TABLE moderation_actions (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id bigint NOT NULL REFERENCES moderation_runs(id),
    finding_id bigint NOT NULL REFERENCES sweep_findings(id),
    revision bigint NOT NULL,
    rule text NOT NULL,
    acted_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    previous_listing jsonb,
    written_at timestamptz,
    undone_at timestamptz,
    UNIQUE (finding_id,revision)
);
CREATE INDEX moderation_actions_recent ON moderation_actions(acted_at);
