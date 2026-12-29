-- Defaults preserve existing grants while old and new processes coexist.
-- Enable restrictions only after all writers support them.
SET LOCAL lock_timeout = '1s';
ALTER TABLE github_namespace_owners
    ADD COLUMN require_login boolean NOT NULL DEFAULT false,
    ADD COLUMN reserved_servers text[] NOT NULL DEFAULT '{}',
    ADD CONSTRAINT reserved_servers_require_login
        CHECK (require_login OR cardinality(reserved_servers) = 0);
