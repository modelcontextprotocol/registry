-- Keep signed OSV deliveries independent from the full sweep comparison
-- and approval snapshot, while serializing both on the same row.
SET LOCAL lock_timeout = '1s';
ALTER TABLE sweep_preview ADD COLUMN osv_plan jsonb;
