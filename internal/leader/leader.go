// Package leader elects one control plane among several sharing a Postgres
// database, with a lease kept in a table.
//
// A candidate takes the lease if nobody holds it or the holder's lease has
// expired; taking it increases the term. The holder renews it well before it
// expires. All times are Postgres's own clock (now()), so machines whose
// clocks disagree cannot disagree about who leads. The term doubles as a
// fencing token: store.Postgres refuses writes from anyone but the current
// holder of the current term, so a paused former leader that wakes up cannot
// overwrite its successor's work.
package leader

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Elector struct {
	Pool   *pgxpool.Pool
	Name   string        // the role, e.g. "control-plane"
	Holder string        // unique per process; NewHolderID makes one
	TTL    time.Duration // lease length; renewed every TTL/3
	Log    *slog.Logger
}

// NewHolderID is the host name, the process id and random bytes.
func NewHolderID() string {
	host, _ := os.Hostname()
	b := make([]byte, 4)
	rand.Read(b)
	return fmt.Sprintf("%s/%d/%s", host, os.Getpid(), hex.EncodeToString(b))
}

func (e *Elector) secs() float64 { return e.TTL.Seconds() }

// TryAcquire takes the lease if it is free or expired, returning the new term.
func (e *Elector) TryAcquire(ctx context.Context) (term int64, ok bool, err error) {
	err = e.Pool.QueryRow(ctx, `
		INSERT INTO haven_leader (name, holder, term, expires)
		VALUES ($1, $2, 1, now() + make_interval(secs => $3))
		ON CONFLICT (name) DO UPDATE
		   SET holder = EXCLUDED.holder, term = haven_leader.term + 1, expires = EXCLUDED.expires
		 WHERE haven_leader.expires < now()
		RETURNING term`, e.Name, e.Holder, e.secs()).Scan(&term)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return term, err == nil, err
}

// Campaign blocks until this process holds the lease, or ctx ends.
func (e *Elector) Campaign(ctx context.Context) (int64, error) {
	every := e.TTL / 3
	logged := false
	for {
		term, ok, err := e.TryAcquire(ctx)
		if ok {
			return term, nil
		}
		if err != nil && e.Log != nil {
			e.Log.Warn("leader election: database error", "err", err)
		} else if !logged && e.Log != nil {
			e.Log.Info("standing by: another control plane holds the lease", "lease", e.Name)
			logged = true
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(every):
		}
	}
}

// renew extends the lease if this process still holds this term.
func (e *Elector) renew(ctx context.Context, term int64) (bool, error) {
	tag, err := e.Pool.Exec(ctx, `
		UPDATE haven_leader SET expires = now() + make_interval(secs => $4)
		 WHERE name = $1 AND holder = $2 AND term = $3 AND expires > now()`, e.Name, e.Holder, term, e.secs())
	return err == nil && tag.RowsAffected() == 1, err
}

// Hold renews the lease until ctx ends or renewal fails. The returned
// channel closes when leadership is lost or may have been lost: a renewal
// refused, or no successful renewal for longer than the lease minus a
// safety margin, timed on this machine from when each request was sent.
func (e *Elector) Hold(ctx context.Context, term int64) <-chan struct{} {
	lost := make(chan struct{})
	go func() {
		defer close(lost)
		every := e.TTL / 3
		validUntil := time.Now().Add(e.TTL - every)
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
			sent := time.Now()
			rctx, cancel := context.WithTimeout(ctx, every)
			ok, err := e.renew(rctx, term)
			cancel()
			switch {
			case ok:
				validUntil = sent.Add(e.TTL - every)
			case err == nil:
				if e.Log != nil {
					e.Log.Error("leadership lost: the lease belongs to someone else now", "term", term)
				}
				return
			case time.Now().After(validUntil):
				if e.Log != nil {
					e.Log.Error("leadership lost: could not renew the lease in time", "err", err)
				}
				return
			}
		}
	}()
	return lost
}

// Resign gives the lease up at once, so a standby takes over without
// waiting for it to expire (a planned shutdown).
func (e *Elector) Resign(ctx context.Context, term int64) error {
	_, err := e.Pool.Exec(ctx, `UPDATE haven_leader SET expires = now() - interval '1 millisecond'
		 WHERE name = $1 AND holder = $2 AND term = $3`, e.Name, e.Holder, term)
	return err
}
