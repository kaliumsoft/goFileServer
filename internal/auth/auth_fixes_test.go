package auth

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/netip"
	"testing"

	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/kv"
	"kaliumstorage/internal/users"
)

func TestMain(m *testing.M) { dbtest.Main(m) }

func TestClientIPWalksForwardedForPastTrustedProxies(t *testing.T) {
	a := &Auth{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	cases := []struct{ remote, xff, want string }{
		{"198.51.100.1:1000", "203.0.113.9", "198.51.100.1"},           // untrusted peer: XFF ignored
		{"10.0.0.1:1000", "203.0.113.9", "203.0.113.9"},                // one proxy
		{"10.0.0.2:1000", "203.0.113.9, 10.0.0.1", "203.0.113.9"},      // two proxies
		{"10.0.0.2:1000", "198.51.100.66, 203.0.113.9", "203.0.113.9"}, // client-supplied first hop is not believed
		{"10.0.0.1:1000", "", "10.0.0.1"},                              // trusted peer, no header
		{"10.0.0.1:1000", "garbage, 10.0.0.2", "10.0.0.2"},             // stop at unparsable hop
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := a.ClientIP(r); got != c.want {
			t.Errorf("remote %s xff %q: got %s want %s", c.remote, c.xff, got, c.want)
		}
	}
}

func TestAccountPasswordFailsClosedWhenCountersUnreadable(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fs.Close)
	us := &users.Service{DB: d, Files: fs}
	if _, err := us.Create(ctx, "alice", "", "", "test-password-123", false); err != nil {
		t.Fatal(err)
	}
	app, err := us.NewAppPassword(ctx, mustID(t, us, "alice"), "desktop")
	if err != nil {
		t.Fatal(err)
	}
	down := errors.New("redis down")
	broken := &Auth{Users: us, KV: kv.Broken(down)}
	working := &Auth{Users: us, KV: kv.New(d)}

	r := httptest.NewRequest("GET", "/", nil)
	r.SetBasicAuth("alice", "test-password-123")
	if _, err := broken.Authenticate(r); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("account password with store down: %v, want ErrUnavailable", err)
	}
	r = httptest.NewRequest("GET", "/", nil)
	r.SetBasicAuth("alice", app)
	if _, err := broken.Authenticate(r); err != nil {
		t.Fatalf("app password with store down: %v", err)
	}
	r = httptest.NewRequest("GET", "/", nil)
	r.SetBasicAuth("alice", "test-password-123")
	if _, err := working.Authenticate(r); err != nil {
		t.Fatalf("account password with store up: %v", err)
	}
}

func mustID(t *testing.T, us *users.Service, name string) int64 {
	t.Helper()
	u, err := us.ByName(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// A database that cannot be asked is not a wrong password: no 401 and no counted failure.
func TestDatabaseErrorIsNotAFailedLogin(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fs.Close)
	us := &users.Service{DB: d, Files: fs}
	if _, err := us.Create(ctx, "alice", "", "", "test-password-123", false); err != nil {
		t.Fatal(err)
	}
	app, err := us.NewAppPassword(ctx, mustID(t, us, "alice"), "desktop")
	if err != nil {
		t.Fatal(err)
	}
	a := &Auth{Users: us, KV: kv.New(d)}
	check := func(table, password string) {
		t.Helper()
		if _, err := d.Exec(ctx, `ALTER TABLE `+table+` RENAME TO gone`); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/", nil)
		r.SetBasicAuth("alice", password)
		if _, err := a.Authenticate(r); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("without %s: %v, want ErrUnavailable", table, err)
		}
		if n, err := a.counted(ctx, AccountKey("alice")); err != nil || n != 0 {
			t.Fatalf("without %s: %d failures counted, %v", table, n, err)
		}
		if _, err := d.Exec(ctx, `ALTER TABLE gone RENAME TO `+table); err != nil {
			t.Fatal(err)
		}
	}
	check("app_passwords", app)
	check("users", app)
	check("users", "test-password-123")
}
