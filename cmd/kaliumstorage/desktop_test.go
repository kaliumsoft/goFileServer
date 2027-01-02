package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/db"
)

// TestDesktopSync exercises the installed Nextcloud client rather than a protocol imitation.
func TestDesktopSync(t *testing.T) {
	client := os.Getenv("KALIUMSTORAGE_NEXTCLOUDCMD")
	if client == "" {
		t.Skip("set KALIUMSTORAGE_NEXTCLOUDCMD to the nextcloudcmd executable")
	}
	dir := t.TempDir()
	local := filepath.Join(dir, "desktop")
	if err := os.Mkdir(local, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KALIUMSTORAGE_ADMIN_USER", "admin")
	t.Setenv("KALIUMSTORAGE_ADMIN_PASSWORD", "desktop-test-password")
	d, err := db.Open("sqlite", filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	var handler http.Handler
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	cfg := &config.Config{BaseURL: server.URL, DataDir: dir}
	ap, err := newServer(context.Background(), cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ap.files.Close)
	handler = ap.handler
	e := &env{t: t, url: server.URL, user: "admin", pass: "desktop-test-password"}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(local, name), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-2 * time.Second)
		if err := os.Chtimes(filepath.Join(local, name), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(local, name))
		if err != nil || string(b) != want {
			t.Fatalf("desktop %s: got %q, %v; want %q", name, b, err, want)
		}
	}
	sync := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, client, "--non-interactive", "--logdebug", "--max-sync-retries", "2", local, server.URL)
		command.Env = append(os.Environ(), "NC_USER=admin", "NC_PASSWORD=desktop-test-password")
		output, err := command.CombinedOutput()
		if err != nil {
			if len(output) > 16000 {
				output = output[len(output)-16000:]
			}
			t.Fatalf("Nextcloud client failed: %v\n%s", err, output)
		}
		t.Logf("Nextcloud sync completed (%d log bytes)", len(output))
	}
	for _, name := range []string{"from-desktop.txt", "delete-on-desktop.txt", "rename-on-desktop.txt"} {
		write(name, "desktop original "+name)
	}
	for _, name := range []string{"from-server.txt", "delete-on-server.txt", "rename-on-server.txt"} {
		e.expect(e.do("PUT", davRoot+"/"+name, strings.NewReader("server original "+name)), 201)
	}
	sync()
	read("from-server.txt", "server original from-server.txt")
	if got := e.expect(e.do("GET", davRoot+"/from-desktop.txt", nil), 200); got != "desktop original from-desktop.txt" {
		t.Fatalf("desktop upload: %q", got)
	}
	write("from-desktop.txt", "desktop changed and longer")
	if err := os.Rename(filepath.Join(local, "rename-on-desktop.txt"), filepath.Join(local, "desktop-renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(local, "delete-on-desktop.txt")); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("PUT", davRoot+"/from-server.txt", strings.NewReader("server changed and longer")), 204)
	e.expect(e.do("MOVE", davRoot+"/rename-on-server.txt", nil, "Destination", server.URL+davRoot+"/server-renamed.txt"), 201)
	e.expect(e.do("DELETE", davRoot+"/delete-on-server.txt", nil), 204)
	sync()
	read("from-server.txt", "server changed and longer")
	read("server-renamed.txt", "server original rename-on-server.txt")
	for _, name := range []string{"delete-on-server.txt", "rename-on-server.txt"} {
		if _, err := os.Stat(filepath.Join(local, name)); !os.IsNotExist(err) {
			t.Fatalf("deleted/renamed server file remains on desktop: %s (%v)", name, err)
		}
	}
	if got := e.expect(e.do("GET", davRoot+"/from-desktop.txt", nil), 200); got != "desktop changed and longer" {
		t.Fatalf("desktop update: %q", got)
	}
	e.expect(e.do("GET", davRoot+"/desktop-renamed.txt", nil), 200)
	e.expect(e.do("GET", davRoot+"/rename-on-desktop.txt", nil), 404)
	e.expect(e.do("GET", davRoot+"/delete-on-desktop.txt", nil), 404)
	sync()
}
