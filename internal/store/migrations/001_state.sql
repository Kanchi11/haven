-- The control plane's state as one versioned document, and the leadership
-- lease. Every write to the state is conditional on its version and on the
-- writer still holding the lease (see store.Postgres.Update).
CREATE TABLE haven_state (
    id         smallint    PRIMARY KEY CHECK (id = 1),
    version    bigint      NOT NULL,
    body       jsonb       NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE haven_leader (
    name    text        PRIMARY KEY,
    holder  text        NOT NULL,
    term    bigint      NOT NULL,
    expires timestamptz NOT NULL
);
