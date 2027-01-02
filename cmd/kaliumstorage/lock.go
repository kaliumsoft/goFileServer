package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

// Every running server holds lockFile shared and an offline command holds it exclusively, because the two do not
// share the path locks of vfs.
// shortcut: it only sees processes that share this data folder; use a database lock if servers run on several hosts.
const lockFile = ".kaliumstorage-lock"

var errLocked = errors.New("locked")

// lockDataDir returns the function that releases the lock. The operating system also releases it when the process dies.
// It takes the old name's lock as well, so processes from before the rename are seen.
func lockDataDir(dir string, exclusive bool) (func(), error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create data folder %q; check data_dir and folder permissions: %w", dir, err)
	}
	unlock, err := lockOne(dir, lockFile, exclusive)
	if err != nil {
		return nil, err
	}
	unlockLegacy, err := lockOne(dir, legacyLockFile, exclusive)
	if err != nil {
		unlock()
		return nil, err
	}
	return func() { unlockLegacy(); unlock() }, nil
}

func lockOne(dir, name string, exclusive bool) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock data folder: %w", err)
	}
	if err := flock(f, exclusive); err != nil {
		f.Close()
		switch {
		case !errors.Is(err, errLocked):
			return nil, fmt.Errorf("lock data folder %q: %w", dir, err)
		case exclusive:
			return nil, fmt.Errorf("a server or another offline command is using %q: stop the server first", dir)
		}
		return nil, fmt.Errorf("an offline command such as scan is using %q: start the server when it has finished", dir)
	}
	return func() { f.Close() }, nil
}

// stopped is offline for commands that must not run next to a server.
func stopped(cfgPath string, fn func(ctx context.Context, us *users.Service, vs *vfs.Service) error) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("read configuration: %w", err)
	}
	unlock, err := lockDataDir(cfg.DataDir, true)
	if err != nil {
		return err
	}
	defer unlock()
	return offline(cfgPath, fn)
}
