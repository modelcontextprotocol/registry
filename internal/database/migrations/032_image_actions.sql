-- Image actions refer to an issue in the immutable signed run. The issue
-- indexes the first item of a group for a single listing revision.
SET LOCAL lock_timeout = '1s';
ALTER TABLE moderation_actions
    ADD COLUMN image_issue integer CHECK (image_issue >= 0),
    DROP CONSTRAINT action_origin,
    ADD CONSTRAINT action_origin CHECK (
        num_nonnulls(finding_id, endpoint_watch_id, image_issue) = 1
        AND (endpoint_watch_id IS NOT NULL) = (rule = 'endpoint')
        AND (image_issue IS NOT NULL) = (rule IN ('image-hold', 'image-remove'))
    ),
    ADD UNIQUE (run_id, image_issue);
