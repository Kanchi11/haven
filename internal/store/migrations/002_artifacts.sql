-- Build artifacts (gzipped source archives, named by SHA-256), so a control
-- plane on another machine can serve any release to agents.
CREATE TABLE haven_artifacts (
    sha     text        PRIMARY KEY CHECK (sha ~ '^[0-9a-f]{64}$'),
    data    bytea       NOT NULL,
    size    bigint      NOT NULL,
    created timestamptz NOT NULL DEFAULT now()
);
