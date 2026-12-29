-- Separate from moderation_policy, publication blocks and actionable findings.
CREATE TABLE endpoint_watches (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    incident bigint NOT NULL CHECK (incident > 0),
    host text NOT NULL,
    fingerprint text NOT NULL,
    actor text NOT NULL,
    reason text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz
);
CREATE UNIQUE INDEX endpoint_watch_unique ON endpoint_watches(fingerprint) WHERE revoked_at IS NULL;

-- One observation per watched endpoint and listing. Reads exclude old revisions,
-- deleted listings and retired watches. No copy of the remote URL is needed.
CREATE TABLE endpoint_matches (
    watch_id bigint NOT NULL REFERENCES endpoint_watches(id),
    server_name text NOT NULL,
    version text NOT NULL,
    updated_at timestamptz NOT NULL,
    exact boolean NOT NULL,
    source text NOT NULL,
    verified_at timestamptz,
    reported boolean NOT NULL DEFAULT false,
    PRIMARY KEY (watch_id, server_name, version)
);
