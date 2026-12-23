-- A durable job queue. Workers claim jobs with FOR UPDATE SKIP LOCKED, so
-- any number of them can share the table without taking each other's
-- jobs, and hold a claim for a lease: a worker that dies lets its lease run
-- out, and the job goes to another worker.
CREATE TABLE haven_jobs (
    id           bigserial   PRIMARY KEY,
    kind         text        NOT NULL,
    payload      jsonb       NOT NULL,
    state        text        NOT NULL DEFAULT 'ready' CHECK (state IN ('ready', 'done', 'dead')),
    run_at       timestamptz NOT NULL DEFAULT now(),
    attempts     int         NOT NULL DEFAULT 0,
    max_attempts int         NOT NULL DEFAULT 3 CHECK (max_attempts > 0),
    locked_until timestamptz,
    last_error   text        NOT NULL DEFAULT '',
    created      timestamptz NOT NULL DEFAULT now(),
    finished     timestamptz
);
CREATE INDEX haven_jobs_ready ON haven_jobs (kind, run_at, id) WHERE state = 'ready';
