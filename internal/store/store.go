// Package store holds every Postgres transaction in the system.
//
// Lock order, to rule out deadlocks: case or appeal row first, then account row.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/luongthehoang200/streamwarden/internal/policy"
)

//go:embed schema.sql
var schema string

var (
	ErrNotFound = errors.New("not found")
	// ErrConflict means the request was well-formed but lost to the current
	// state: a lease that was taken over, or an appeal that already exists.
	ErrConflict  = errors.New("conflict")
	ErrForbidden = errors.New("forbidden")
)

type Store struct {
	db      *pgxpool.Pool
	strikes policy.Strikes
}

func Open(ctx context.Context, url string, strikes policy.Strikes) (*Store, error) {
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	s := &Store{db, strikes}
	// Several replicas may start together; CREATE ... IF NOT EXISTS is not safe
	// against a concurrent copy of itself.
	err = s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7316001)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close()                         { s.db.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.db.Ping(ctx) }

func (s *Store) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, fn)
}

func audit(ctx context.Context, tx pgx.Tx, actor, action, target string, detail any) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO audit_log (actor, action, target, detail) VALUES ($1, $2, $3, $4)`,
		actor, action, target, detail)
	return err
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// dbNow reads the clock after any lock wait. Postgres' now() is the transaction's
// start time: two transactions queued on the same account lock could then store
// timestamps in the opposite order to the one they committed in.
func dbNow(ctx context.Context, tx pgx.Tx) (t time.Time, err error) {
	err = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&t)
	return t, err
}
