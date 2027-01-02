-- Existing and future watches start in observation mode.
SET LOCAL lock_timeout = '1s';
ALTER TABLE endpoint_watches
    ADD COLUMN enforcing boolean NOT NULL DEFAULT false,
    ADD COLUMN mode_revision bigint NOT NULL DEFAULT 1,
    ADD COLUMN mode_changed_at timestamptz NOT NULL DEFAULT now();

-- Reuse action IDs, daily limits, before-images and rollback for watch holds.
ALTER TABLE moderation_actions
    ALTER COLUMN finding_id DROP NOT NULL,
    ADD COLUMN endpoint_watch_id bigint REFERENCES endpoint_watches(id),
    ADD CONSTRAINT action_origin CHECK (
        (finding_id IS NOT NULL AND endpoint_watch_id IS NULL AND rule <> 'endpoint') OR
        (finding_id IS NULL AND endpoint_watch_id IS NOT NULL AND rule = 'endpoint')
    );

-- Private continuity evidence for the next preview. Never an enforcement input.
ALTER TABLE sweep_preview ADD COLUMN repository_history jsonb;
