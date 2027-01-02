-- Short-lived reservations for advisory HTTPS probes across API replicas.
-- No listing, URL, IP address or response data is stored.
CREATE TABLE publication_probes (
    endpoint bytea PRIMARY KEY,
    namespace bytea NOT NULL,
    host bytea NOT NULL,
    ip bytea NOT NULL,
    requests smallint NOT NULL CHECK (requests BETWEEN 1 AND 3),
    reserved_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    cooldown_until timestamptz NOT NULL DEFAULT '-infinity'
);
