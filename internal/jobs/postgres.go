package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Postgres is a Queue in the haven_jobs table (store.Migrate creates it).
type Postgres struct{ pool *pgxpool.Pool }

// NewPostgres returns the queue in pool's database.
func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

func (p *Postgres) Enqueue(ctx context.Context, kind string, payload any, maxAttempts int) (int64, error) {
	data, err := encode(payload)
	if err != nil {
		return 0, err
	}
	if maxAttempts < 1 {
		maxAttempts = 3
	}
	var id int64
	err = p.pool.QueryRow(ctx,
		`INSERT INTO haven_jobs (kind, payload, max_attempts) VALUES ($1, $2, $3) RETURNING id`,
		kind, data, maxAttempts).Scan(&id)
	return id, err
}

func (p *Postgres) Claim(ctx context.Context, kinds []string, lease time.Duration) (*Job, error) {
	// Jobs whose last worker died on their last attempt are set aside first.
	_, err := p.pool.Exec(ctx, `
		UPDATE haven_jobs SET state = 'dead', finished = now(),
		       last_error = CASE WHEN last_error = '' THEN 'the worker stopped answering on its last attempt' ELSE last_error END
		WHERE state = 'ready' AND kind = ANY($1) AND attempts >= max_attempts AND locked_until < now()`, kinds)
	if err != nil {
		return nil, err
	}
	var j Job
	err = p.pool.QueryRow(ctx, `
		UPDATE haven_jobs SET attempts = attempts + 1, locked_until = now() + $2::interval
		WHERE id = (
			SELECT id FROM haven_jobs
			WHERE state = 'ready' AND kind = ANY($1) AND run_at <= now()
			  AND (locked_until IS NULL OR locked_until < now()) AND attempts < max_attempts
			ORDER BY run_at, id
			FOR UPDATE SKIP LOCKED
			LIMIT 1)
		RETURNING id, kind, payload, attempts`, kinds, lease).Scan(&j.ID, &j.Kind, &j.Payload, &j.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// held runs an update that applies only while the caller's lease is live.
func (p *Postgres) held(ctx context.Context, sql string, args ...any) error {
	tag, err := p.pool.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrLost
	}
	return nil
}

const live = ` AND state = 'ready' AND locked_until > now()`

func (p *Postgres) Extend(ctx context.Context, id int64, lease time.Duration) error {
	return p.held(ctx, `UPDATE haven_jobs SET locked_until = now() + $2::interval WHERE id = $1`+live, id, lease)
}

func (p *Postgres) Complete(ctx context.Context, id int64) error {
	return p.held(ctx, `UPDATE haven_jobs SET state = 'done', finished = now(), locked_until = NULL WHERE id = $1`+live, id)
}

func (p *Postgres) Fail(ctx context.Context, id int64, cause error) error {
	// The same back-off as Backoff: 2^attempts seconds, at most 5 minutes.
	return p.held(ctx, `
		UPDATE haven_jobs SET last_error = $2, locked_until = NULL,
		       state    = CASE WHEN attempts >= max_attempts THEN 'dead' ELSE 'ready' END,
		       finished = CASE WHEN attempts >= max_attempts THEN now() END,
		       run_at   = now() + make_interval(secs => least(power(2, attempts), 300))
		WHERE id = $1`+live, id, cause.Error())
}

func (p *Postgres) Pending(ctx context.Context, kind string) ([]Info, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, kind, payload, state, attempts, last_error, run_at FROM haven_jobs
		WHERE kind = $1 AND state <> 'done' ORDER BY id`, kind)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Info, error) {
		var i Info
		err := r.Scan(&i.ID, &i.Kind, &i.Payload, &i.State, &i.Attempts, &i.LastError, &i.RunAt)
		return i, err
	})
}
