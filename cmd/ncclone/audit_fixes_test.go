package main

import (
	"context"
	"strings"
	"testing"

	"ncclone/internal/config"
	"ncclone/internal/dbtest"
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
