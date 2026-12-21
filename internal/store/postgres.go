package store

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

var (
	// ErrConflict: another writer changed the state since this one read it.
	// The cached state has been reloaded; the caller may retry.
	ErrConflict = errors.New("store: the state changed underneath this write")
	// ErrNotLeader: this process no longer holds the leadership lease, so its
	// write was refused (fencing). It must stop acting as the control plane.
	ErrNotLeader = errors.New("store: not the leader")
)

// Fence names the lease a writer must hold for its writes to be accepted.
type Fence struct {
	Name, Holder string
	Term         int64
}

// Postgres is a Store kept in Postgres. Reads come from an in-memory copy;
// each Update writes the whole new state in one statement that succeeds only
// if the version is unchanged and, when a fence is set, the writer's lease is
// still live by Postgres's own clock. Either check failing means another
// control plane took over or wrote, which is how split-brain is prevented.
type Postgres struct {
	pool    *pgxpool.Pool
	mu      sync.RWMutex
	state   *State
	version int64
	fence   *Fence
}

// OpenPostgres connects, applies pending migrations and loads the state.
func OpenPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if err := Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	p := &Postgres{pool: pool}
	if err := p.load(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return p, nil
}

// Pool is the connection pool, for the leader elector.
func (p *Postgres) Pool() *pgxpool.Pool { return p.pool }

func (p *Postgres) Close() { p.pool.Close() }

// Reload replaces the cached state with what is in Postgres now; a standby
// calls it when it becomes the leader.
func (p *Postgres) Reload(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.load(ctx)
}

// SetFence makes every later write conditional on holding this lease.
func (p *Postgres) SetFence(f Fence) {
	p.mu.Lock()
	p.fence = &f
	p.mu.Unlock()
}

func emptyState() *State {
	return &State{Apps: map[string]*App{}, Releases: map[string]*Release{}, Tokens: map[string]*Token{}}
}

func (p *Postgres) load(ctx context.Context) error {
	body, _ := json.Marshal(emptyState())
	if _, err := p.pool.Exec(ctx, `INSERT INTO haven_state (id, version, body) VALUES (1, 0, $1) ON CONFLICT (id) DO NOTHING`, body); err != nil {
		return err
	}
	var raw []byte
	var version int64
	if err := p.pool.QueryRow(ctx, `SELECT version, body FROM haven_state WHERE id = 1`).Scan(&version, &raw); err != nil {
		return err
	}
	st := emptyState()
	if err := json.Unmarshal(raw, st); err != nil {
		return fmt.Errorf("store: state in Postgres is corrupt: %w", err)
	}
	if st.Apps == nil {
		st.Apps = map[string]*App{}
	}
	if st.Releases == nil {
		st.Releases = map[string]*Release{}
	}
	if st.Tokens == nil {
		st.Tokens = map[string]*Token{}
	}
	p.state, p.version = st, version
	return nil
}

func (p *Postgres) View(fn func(*State)) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	fn(p.state)
}

func (p *Postgres) Update(fn func(*State) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	next, err := clone(p.state)
	if err != nil {
		return err
	}
	if err := fn(next); err != nil {
		return err
	}
	body, err := json.Marshal(next)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	q := `UPDATE haven_state SET body = $1, version = version + 1, updated_at = now() WHERE id = 1 AND version = $2`
	args := []any{body, p.version}
	if p.fence != nil {
		q += ` AND EXISTS (SELECT 1 FROM haven_leader WHERE name = $3 AND holder = $4 AND term = $5 AND expires > now())`
		args = append(args, p.fence.Name, p.fence.Holder, p.fence.Term)
	}
	tag, err := p.pool.Exec(ctx, q, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		p.state, p.version = next, p.version+1
		return nil
	}
	// Refused: find out why, and resynchronise.
	if p.fence != nil {
		var live bool
		err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM haven_leader WHERE name = $1 AND holder = $2 AND term = $3 AND expires > now())`,
			p.fence.Name, p.fence.Holder, p.fence.Term).Scan(&live)
		if err == nil && !live {
			return ErrNotLeader
		}
	}
	if err := p.load(ctx); err != nil {
		return err
	}
	return ErrConflict
}

// Migrate applies the embedded migrations not yet recorded, in order, each
// in its own transaction, holding an advisory lock so two control planes
// starting together do not both apply one.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(files)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	const lockID = 0x6861_7665_6e // "haven"
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, lockID)
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS haven_migrations (version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	for _, f := range files {
		base := strings.TrimPrefix(f, "migrations/")
		n, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("store: migration %s must start with a number", base)
		}
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM haven_migrations WHERE version = $1)`, n).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sql, _ := migrations.ReadFile(f)
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("store: migration %s: %w", base, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO haven_migrations (version) VALUES ($1)`, n); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

// PutArtifact stores an artifact's bytes under its SHA-256. Storing one that
// is already there is a no-op: the name is the content.
func (p *Postgres) PutArtifact(ctx context.Context, sha string, data []byte) error {
	_, err := p.pool.Exec(ctx, `INSERT INTO haven_artifacts (sha, data, size) VALUES ($1, $2, $3) ON CONFLICT (sha) DO NOTHING`,
		sha, data, len(data))
	return err
}

// GetArtifact returns an artifact's bytes, or ErrNotFound.
func (p *Postgres) GetArtifact(ctx context.Context, sha string) ([]byte, error) {
	var data []byte
	err := p.pool.QueryRow(ctx, `SELECT data FROM haven_artifacts WHERE sha = $1`, sha).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return data, err
}
