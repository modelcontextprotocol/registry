CREATE TABLE blocked_namespaces (
    namespace text PRIMARY KEY CHECK (namespace = lower(namespace))
);

-- Carry the existing production policy forward once. Subsequent unblocks persist.
INSERT INTO blocked_namespaces (namespace) VALUES ('io.github.zz959397ghb');
