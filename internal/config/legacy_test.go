package config

// legacy name, removed in 1.1

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyEnv(t *testing.T) {
	t.Setenv("KALIUMSTORAGE_BASE_URL", "")
	t.Setenv("NCCLONE_BASE_URL", "http://old.example")
	t.Setenv("KALIUMSTORAGE_REDIS_URL", "redis://new")
	t.Setenv("NCCLONE_REDIS_URL", "redis://old")
	t.Setenv("KALIUMSTORAGE_SLM_TIME_SCALE", "")
	t.Setenv("NCCLONE_SLM_TIME_SCALE", "7")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseURL != "http://old.example" || c.Redis != "redis://new" || c.SLM.TimeScale != 7 {
		t.Errorf("base_url %q redis %q time_scale %v", c.BaseURL, c.Redis, c.SLM.TimeScale)
	}
}

func TestLegacyDatabase(t *testing.T) {
	t.Setenv("KALIUMSTORAGE_BASE_URL", "http://localhost")
	dir := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(cfg, "data_dir: "+dir+"\n")
	old, target := filepath.Join(dir, "ncclone.db"), filepath.Join(dir, "kaliumstorage.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		write(old+suffix, "data"+suffix)
	}
	c, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !c.LegacyDB || c.Database.DSN != old {
		t.Fatalf("before the rename: %v %q", c.LegacyDB, c.Database.DSN)
	}
	if err := c.MigrateLegacyDB(); err != nil {
		t.Fatal(err)
	}
	if c.LegacyDB || c.Database.DSN != target {
		t.Fatalf("after the rename: %v %q", c.LegacyDB, c.Database.DSN)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if b, err := os.ReadFile(target + suffix); err != nil || string(b) != "data"+suffix {
			t.Errorf("%s: %q %v", suffix, b, err)
		}
		if _, err := os.Stat(old + suffix); err == nil {
			t.Errorf("%s still there", old+suffix)
		}
	}

	// With both present, the new one is used; an explicit DSN is never touched.
	write(old, "stale")
	if c, err = Load(cfg); err != nil || c.LegacyDB || c.Database.DSN != target {
		t.Fatalf("both present: %v %+v", err, c)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	write(cfg, "data_dir: "+dir+"\ndatabase:\n  dsn: "+old+"\n")
	if c, err = Load(cfg); err != nil || c.LegacyDB || c.Database.DSN != old {
		t.Fatalf("explicit dsn: %v %+v", err, c)
	}
}
