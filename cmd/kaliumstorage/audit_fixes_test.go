package main

import (
	"context"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/dbtest"
)

// An https base_url means a reverse proxy: without trusted_proxies every client would share the proxy's address for
// throttling, so the server must refuse to start.
func TestNewServerRefusesHTTPSWithoutTrustedProxies(t *testing.T) {
	cfg := &config.Config{BaseURL: "https://files.example.test", DataDir: t.TempDir()}
	_, err := newServer(context.Background(), cfg, dbtest.Open(t))
	if err == nil || !strings.Contains(err.Error(), "trusted_proxies") {
		t.Fatalf("https without trusted_proxies started: %v", err)
	}
}

// With an https base_url every answer tells browsers to stay on https. A plain http server must not send it.
func TestHTTPSServerSendsHSTS(t *testing.T) {
	for base, want := range map[string]string{"https://files.example.test/cloud": "max-age=31536000", "http://files.example.test/cloud": ""} {
		cfg := &config.Config{BaseURL: base, DataDir: t.TempDir(), TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}
		ap, err := newServer(context.Background(), cfg, dbtest.Open(t))
		if err != nil {
			t.Fatal(err)
		}
		defer ap.files.Close()
		for _, p := range []string{"/cloud/login", "/cloud/status.php", "/cloud/remote.php/dav/", "/outside"} {
			w := httptest.NewRecorder()
			ap.handler.ServeHTTP(w, httptest.NewRequest("GET", p, nil))
			if got := w.Header().Get("Strict-Transport-Security"); got != want {
				t.Errorf("%s with %s: %d, header %q, want %q", p, base, w.Code, got, want)
			}
		}
	}
}
