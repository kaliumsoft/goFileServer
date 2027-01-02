package main

// legacy name, removed in 1.1

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/db"
)

func legacyTestConfig(t *testing.T) (dir, cfg string) {
	t.Setenv("KALIUMSTORAGE_ADMIN_USER", "")
	dir = t.TempDir()
	cfg = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("base_url: http://localhost\nlisten: 127.0.0.1:0\ndata_dir: "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, cfg
}

// An old server holds only its own lock file.
func TestOldServerIsDetected(t *testing.T) {
	dir, cfg := legacyTestConfig(t)
	old, err := lockOne(dir, legacyLockFile, false)
	if err != nil {
		t.Fatal(err)
	}
	defer old()
	if err := scanCmd(cfg, nil, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "stop the server first") {
		t.Error("scan next to an old server:", err)
	}
	db := filepath.Join(dir, "ncclone.db")
	if err := os.WriteFile(db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(cfg); err == nil || !strings.Contains(err.Error(), "stop the server first") {
		t.Error("start next to an old server with its database:", err)
	}
	if _, err := os.Stat(db); err != nil {
		t.Error("database of the running old server was renamed:", err)
	}
}

func TestCommandKeepsOldDatabase(t *testing.T) {
	dir, cfg := legacyTestConfig(t)
	if err := os.WriteFile(filepath.Join(dir, "ncclone.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mountCmd(cfg, []string{"list"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "kaliumstorage.db")); err == nil {
		t.Error("a command created a second database")
	}
}

func TestStopOldServer(t *testing.T) {
	dir, cfg := legacyTestConfig(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() { // what an old server's watchStop does
		for ctx.Err() == nil {
			if os.Remove(filepath.Join(dir, ".ncclone-stop")) == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	if err := stopServer(cfg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{stopFile, legacyStopFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Error(name, "left behind")
		}
	}
}

func TestCommandsWaitForTheStorageRename(t *testing.T) {
	_, cfg := legacyTestConfig(t)
	if err := mountCmd(cfg, []string{"list"}, &bytes.Buffer{}); err != nil { // creates the database
		t.Fatal(err)
	}
	dsn := func() *db.DB {
		c, err := config.Load(cfg)
		if err != nil {
			t.Fatal(err)
		}
		d, err := db.Open(c.Database.Driver, c.Database.DSN)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}()
	defer dsn.Close()
	// An install from before the rename: a storage, and no mark that its folder was renamed.
	for _, q := range []string{`DELETE FROM meta WHERE k = 'internal_folder'`,
		`INSERT INTO storages (kind, config) VALUES ('local', '{"Root":"old"}')`} {
		if _, err := dsn.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	for name, cmd := range map[string]func() error{
		"mount": func() error { return mountCmd(cfg, []string{"list"}, &bytes.Buffer{}) },
		"scan":  func() error { return scanCmd(cfg, nil, &bytes.Buffer{}) },
		"slm":   func() error { return slmCmd(cfg, []string{"cleanup-orphans"}, &bytes.Buffer{}) },
	} {
		if err := cmd(); err == nil || !strings.Contains(err.Error(), "start the server once") {
			t.Error(name, err)
		}
	}
	var out bytes.Buffer
	if err := upgradeCmd(cfg, []string{"-dry-run"}, &out); err != nil || !strings.Contains(out.String(), "storage 1 (") {
		t.Error(out.String(), err)
	}
	if err := upgradeCmd(cfg, nil, &out); err == nil {
		t.Error("upgrade without -dry-run")
	}
}
