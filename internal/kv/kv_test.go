package kv

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"kaliumstorage/internal/dbtest"
)

func TestStores(t *testing.T) {
	ctx := context.Background()
	backends := map[string]func(t *testing.T) *Store{
		"db": func(t *testing.T) *Store {
			d := dbtest.Open(t)
			if err := d.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			return New(d)
		},
		"redis": func(t *testing.T) *Store {
			u := os.Getenv("KALIUMSTORAGE_TEST_REDIS")
			if u == "" {
				t.Skip("KALIUMSTORAGE_TEST_REDIS not set")
			}
			d := dbtest.Open(t)
			if err := d.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			s := New(d)
			if err := s.ConnectRedis(t.Context(), u, time.Hour); err != nil {
				t.Fatal(err)
			}
			return s
		},
	}
	for name, mk := range backends {
		t.Run(name, func(t *testing.T) {
			s := mk(t)
			p := "t" + time.Now().Format("150405.000000") + "/" // isolate from leftovers on a shared Redis

			if _, err := s.Get(ctx, p+"a"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing: %v", err)
			}
			if err := s.Set(ctx, p+"a", "v", time.Minute); err != nil {
				t.Fatal(err)
			}
			if v, err := s.Get(ctx, p+"a"); err != nil || v != "v" {
				t.Fatalf("get: %q %v", v, err)
			}
			s.Set(ctx, p+"exp", "v", 1100*time.Millisecond)
			time.Sleep(1300 * time.Millisecond)
			if _, err := s.Get(ctx, p+"exp"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expired: %v", err)
			}
			if err := s.Delete(ctx, p+"a"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(ctx, p+"a"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("deleted: %v", err)
			}

			s.Set(ctx, p+"t", "x", time.Minute)
			if v, err := s.Take(ctx, p+"t"); err != nil || v != "x" {
				t.Fatalf("take: %q %v", v, err)
			}
			if _, err := s.Take(ctx, p+"t"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("second take: %v", err)
			}

			for want := 1; want <= 3; want++ {
				// the later calls pass a long ttl that must be ignored
				ttl := 1500 * time.Millisecond
				if want > 1 {
					ttl = time.Hour
				}
				if n, err := s.Incr(ctx, p+"c", ttl); err != nil || n != want {
					t.Fatalf("incr: %d %v, want %d", n, err, want)
				}
			}
			time.Sleep(1700 * time.Millisecond)
			if n, err := s.Incr(ctx, p+"c", time.Minute); err != nil || n != 1 {
				t.Fatalf("incr after first ttl: %d %v", n, err)
			}
			if err := s.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRedisFallback(t *testing.T) {
	ctx := t.Context()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s := New(d)
	if err := s.ConnectRedis(ctx, "not a url", time.Hour); err == nil {
		t.Fatal("invalid url accepted")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing answers here until the proxy below starts
	var opts *redis.Options
	if u := os.Getenv("KALIUMSTORAGE_TEST_REDIS"); u != "" {
		if opts, err = redis.ParseURL(u); err != nil {
			t.Fatal(err)
		}
	}
	u := "redis://" + addr
	if opts != nil && opts.Password != "" {
		u = "redis://" + url.UserPassword(opts.Username, opts.Password).String() + "@" + addr
	}
	if err := s.ConnectRedis(ctx, u, 50*time.Millisecond); err != nil {
		t.Fatalf("unreachable redis: %v", err)
	}
	p := "f" + time.Now().Format("150405.000000") + "/"
	if err := s.Set(ctx, p+"a", "v", time.Minute); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Incr(ctx, p+"c", time.Minute); err != nil || n != 1 {
		t.Fatalf("incr on the database: %d %v", n, err)
	}
	if opts == nil {
		t.Skip("KALIUMSTORAGE_TEST_REDIS not set: the switch to Redis is not tested")
	}

	if l, err = net.Listen("tcp", addr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", opts.Addr)
			if err != nil {
				in.Close()
				continue
			}
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
	rows := func() (n int) {
		if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM kv").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for end := time.Now().Add(10 * time.Second); rows() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never switched to redis")
		}
	}
	if v, err := s.Get(ctx, p+"a"); err != nil || v != "v" {
		t.Fatalf("moved value: %q %v", v, err)
	}
	if n, err := s.Incr(ctx, p+"c", time.Minute); err != nil || n != 2 {
		t.Fatalf("moved counter: %d %v", n, err)
	}
}

func TestMain(m *testing.M) { dbtest.Main(m) }
