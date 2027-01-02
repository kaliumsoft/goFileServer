// Package kv holds short-lived shared state (sessions, login-flow tokens, rate limits).
// DB-backed by default; Redis optional for multi-node setups.
package kv

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"sync"
	"time"

	"kaliumstorage/internal/db"
)

var ErrNotFound = errors.New("kv: not found")

type backend interface {
	set(ctx context.Context, k, v string, ttl time.Duration) error
	get(ctx context.Context, k string) (string, error)
	delete(ctx context.Context, k string) error
	take(ctx context.Context, k string) (string, error)
	incr(ctx context.Context, k string, ttl time.Duration) (int, error)
	sweep(ctx context.Context) error
}

type Store struct {
	mu sync.RWMutex // held across each call, so the move to Redis loses no write
	b  backend
}

func New(d *db.DB) *Store { return &Store{b: &dbStore{d}} }

// use locks the current backend until the returned func is called.
func (s *Store) use() (backend, func()) {
	s.mu.RLock()
	return s.b, s.mu.RUnlock
}

func (s *Store) Set(ctx context.Context, k, v string, ttl time.Duration) error {
	b, done := s.use()
	defer done()
	return b.set(ctx, k, v, ttl)
}

func (s *Store) Get(ctx context.Context, k string) (string, error) {
	b, done := s.use()
	defer done()
	return b.get(ctx, k)
}

func (s *Store) Delete(ctx context.Context, k string) error {
	b, done := s.use()
	defer done()
	return b.delete(ctx, k)
}

func (s *Store) Take(ctx context.Context, k string) (string, error) {
	b, done := s.use()
	defer done()
	return b.take(ctx, k)
}

func (s *Store) Incr(ctx context.Context, k string, ttl time.Duration) (int, error) {
	b, done := s.use()
	defer done()
	return b.incr(ctx, k, ttl)
}

func (s *Store) Sweep(ctx context.Context) error {
	b, done := s.use()
	defer done()
	return b.sweep(ctx)
}

type dbStore struct{ db *db.DB }

func (s *dbStore) set(ctx context.Context, k, v string, ttl time.Duration) error {
	_, err := s.db.Exec(ctx, `INSERT INTO kv (k, v, expires_at) VALUES (?, ?, ?)
		ON CONFLICT (k) DO UPDATE SET v = excluded.v, expires_at = excluded.expires_at`,
		k, v, time.Now().Add(ttl).Unix())
	return err
}

func (s *dbStore) get(ctx context.Context, k string) (string, error) {
	var v string
	err := s.db.QueryRow(ctx, `SELECT v FROM kv WHERE k = ? AND expires_at > ?`, k, time.Now().Unix()).Scan(&v)
	if err == sql.ErrNoRows {
		return "", ErrNotFound
	}
	return v, err
}

func (s *dbStore) delete(ctx context.Context, k string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM kv WHERE k = ?`, k)
	return err
}

func (s *dbStore) take(ctx context.Context, k string) (string, error) {
	var v string
	err := s.db.QueryRow(ctx, `DELETE FROM kv WHERE k = ? AND expires_at > ? RETURNING v`, k, time.Now().Unix()).Scan(&v)
	if err == sql.ErrNoRows {
		return "", ErrNotFound
	}
	return v, err
}

func (s *dbStore) incr(ctx context.Context, k string, ttl time.Duration) (int, error) {
	now := time.Now()
	var v string
	err := s.db.QueryRow(ctx, `INSERT INTO kv (k, v, expires_at) VALUES (?, '1', ?)
		ON CONFLICT (k) DO UPDATE SET
		  v = CASE WHEN kv.expires_at > ? THEN CAST(CAST(kv.v AS INTEGER) + 1 AS TEXT) ELSE '1' END,
		  expires_at = CASE WHEN kv.expires_at > ? THEN kv.expires_at ELSE excluded.expires_at END
		RETURNING v`, k, now.Add(ttl).Unix(), now.Unix(), now.Unix()).Scan(&v)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

func (s *dbStore) sweep(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `DELETE FROM kv WHERE expires_at <= ?`, time.Now().Unix())
	return err
}
