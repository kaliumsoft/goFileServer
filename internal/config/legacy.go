package config

// Everything here keeps installs made under the old program name working.
// legacy name, removed in 1.1

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	envPrefix       = "KALIUMSTORAGE_"
	legacyEnvPrefix = "NCCLONE_"
	legacyDBFile    = "ncclone.db"
)

var warnedEnv sync.Map

// Env reads a KALIUMSTORAGE_* variable and falls back to its old NCCLONE_* name when unset.
func Env(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	old := legacyEnvPrefix + strings.TrimPrefix(name, envPrefix)
	v := os.Getenv(old)
	if v != "" {
		if _, warned := warnedEnv.LoadOrStore(old, true); !warned {
			slog.Warn("deprecated environment variable; rename it before 1.1", "old", old, "new", name)
		}
	}
	return v
}

// SQLiteFile is the default SQLite database of a data folder: the old one while only that one exists, so that no
// command creates an empty database next to it. The server then renames it with MigrateLegacyDB.
func SQLiteFile(dataDir string) (path string, legacy bool, err error) {
	path = filepath.Join(dataDir, defaultDBFile)
	// Any other stat error is left to whoever creates the folder or opens the database, which says it better.
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return path, false, nil
	}
	old := filepath.Join(dataDir, legacyDBFile)
	if _, err := os.Stat(old); errors.Is(err, fs.ErrNotExist) {
		return path, false, nil
	} else if err != nil {
		return "", false, err
	}
	return old, true, nil
}

// MigrateLegacyDB renames the old SQLite database to the current name. The caller must hold the data folder lock
// exclusively. The database file goes last, so an interrupted rename is finished by the next start.
// shortcut: a `user` command running at the same moment holds no lock; stop such commands while upgrading.
func (c *Config) MigrateLegacyDB() error {
	if !c.LegacyDB {
		return nil
	}
	old, target := c.Database.DSN, filepath.Join(c.DataDir, defaultDBFile)
	// Another server may have renamed it between Load and the lock.
	if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) {
		for _, suffix := range []string{"-wal", "-shm", ""} {
			if err := os.Rename(old+suffix, target+suffix); err != nil && (suffix == "" || !errors.Is(err, fs.ErrNotExist)) {
				return fmt.Errorf("rename database %q: %w", old+suffix, err)
			}
		}
		slog.Info("renamed database", "from", old, "to", target)
	} else if err != nil {
		return err
	}
	c.Database.DSN, c.LegacyDB = target, false
	return nil
}
