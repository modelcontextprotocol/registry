-- Rolling snapshot for consecutive observations. Keep the manual Cloud
-- Logging import cursor independent so a delivery failure can be backfilled.
CREATE TABLE sweep_preview (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    plan jsonb
);
INSERT INTO sweep_preview DEFAULT VALUES;
