package kv

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

const redisPrefix = "kaliumstorage:"

type redisStore struct{ c *redis.Client }

// ConnectRedis moves a database-backed Store to Redis (redis:// or rediss:// URL). While Redis cannot be reached the
// Store stays on the database and tries again every retry, until ctx ends. Only an invalid URL is an error. The URL is
// never included in errors or logs. Redis failing after the move is not covered: calls then return its errors.
func (s *Store) ConnectRedis(ctx context.Context, url string, retry time.Duration) error {
	o, err := redis.ParseURL(url)
	if err != nil {
		return errors.New("kv: invalid redis url")
	}
	c := redis.NewClient(o)
	err = s.moveTo(ctx, c)
	if err == nil {
		return nil
	}
	slog.Warn("redis unavailable, using the database until it answers", "addr", o.Addr, "err", err)
	go func() {
		t := time.NewTicker(retry)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				c.Close()
				return
			case <-t.C:
				if err := s.moveTo(ctx, c); err != nil {
					slog.Debug("redis still unavailable", "addr", o.Addr, "err", err)
					continue
				}
				slog.Info("redis available, switched from the database", "addr", o.Addr)
				return
			}
		}
	}()
	return nil
}

// moveTo copies the unexpired database entries to Redis, keeping their time to live, then switches to it.
func (s *Store) moveTo(ctx context.Context, c *redis.Client) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil { // before the lock: a dead Redis must not stall callers
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.b.(*dbStore).db
	rows, err := d.Query(ctx, `SELECT k, v, expires_at FROM kv WHERE expires_at > ?`, time.Now().Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	p := c.Pipeline()
	for rows.Next() {
		var k, v string
		var exp int64
		if err := rows.Scan(&k, &v, &exp); err != nil {
			return err
		}
		if ttl := time.Until(time.Unix(exp, 0)); ttl > 0 {
			p.Set(ctx, redisPrefix+k, v, ttl)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if p.Len() > 0 {
		if _, err := p.Exec(ctx); err != nil {
			return err
		}
	}
	if _, err := d.Exec(ctx, `DELETE FROM kv`); err != nil {
		return err
	}
	s.b = &redisStore{c}
	return nil
}

func (r *redisStore) set(ctx context.Context, k, v string, ttl time.Duration) error {
	return r.c.Set(ctx, redisPrefix+k, v, ttl).Err()
}

func (r *redisStore) get(ctx context.Context, k string) (string, error) {
	return nf(r.c.Get(ctx, redisPrefix+k).Result())
}

func (r *redisStore) delete(ctx context.Context, k string) error {
	return r.c.Del(ctx, redisPrefix+k).Err()
}

func (r *redisStore) take(ctx context.Context, k string) (string, error) {
	return nf(r.c.GetDel(ctx, redisPrefix+k).Result())
}

func nf(v string, err error) (string, error) {
	if err == redis.Nil {
		return "", ErrNotFound
	}
	return v, err
}

// TTL is set only when INCR creates the key.
var incrScript = redis.NewScript(`local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return n`)

func (r *redisStore) incr(ctx context.Context, k string, ttl time.Duration) (int, error) {
	return incrScript.Run(ctx, r.c, []string{redisPrefix + k}, ttl.Milliseconds()).Int()
}

func (r *redisStore) sweep(context.Context) error { return nil } // Redis expires keys itself
