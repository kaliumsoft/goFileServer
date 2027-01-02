package auth

import (
	"context"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"testing"

	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/kv"
	"kaliumstorage/internal/users"
)

// Proxies may send one X-Forwarded-For line per hop. The client is the first address past the trusted hops,
// whichever line it is on, so a client-written line cannot choose the counted address.
func TestClientIPReadsEveryForwardedForLine(t *testing.T) {
	a := &Auth{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.2:1000"
	r.Header.Add("X-Forwarded-For", "198.51.100.66") // written by the client
	r.Header.Add("X-Forwarded-For", "203.0.113.9")   // appended by the trusted proxy
	if got := a.ClientIP(r); got != "203.0.113.9" {
		t.Fatalf("client address %s, want 203.0.113.9", got)
	}
}

// Failures from many addresses against one account reach the account-wide ceiling, so a fresh address is refused.
func TestAccountWideThrottleCoversEveryAddress(t *testing.T) {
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
	if _, err := us.Create(ctx, "dave", "", "", "test-password-123", false); err != nil {
		t.Fatal(err)
	}
	a := &Auth{Users: us, KV: kv.New(d)}
	for i := 0; i < maxFailuresPerAccount; i++ {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = fmt.Sprintf("10.1.%d.%d:1000", i/250, i%250)
		a.Fail(r, "dave")
	}
	fresh := httptest.NewRequest("GET", "/", nil)
	fresh.RemoteAddr = "203.0.113.5:1000"
	if !a.Throttled(fresh, "dave") {
		t.Fatal("account not throttled from a new address after distributed failures")
	}
}
