-- Shared across registry replicas and overlapping signed jobs.
SET LOCAL lock_timeout = '1s';
CREATE TABLE sweep_budget (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    owner text,
    started_at timestamptz NOT NULL DEFAULT '-infinity',
    reserved_until timestamptz NOT NULL DEFAULT '-infinity',
    cooldowns jsonb NOT NULL DEFAULT '{}'
);
INSERT INTO sweep_budget DEFAULT VALUES;
ALTER TABLE moderation_actions
    ADD COLUMN recovery_checked_at timestamptz,
    ADD COLUMN recovery_alerted_at timestamptz;
CREATE INDEX moderation_actions_recheck ON moderation_actions (acted_at)
    WHERE undone_at IS NULL AND recovery_alerted_at IS NULL;
