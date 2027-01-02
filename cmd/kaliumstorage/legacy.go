package main

// legacy name, removed in 1.1: this file, and every use of what it declares.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/db"
	"kaliumstorage/internal/legacy"
)

// Lock and stop files of a server or command from before the rename.
const (
	legacyLockFile = ".ncclone-lock"
	legacyStopFile = ".ncclone-stop"
)

func logStorageRename(format string, args ...any) {
	slog.Info("storage folder rename", "detail", fmt.Sprintf(format, args...))
}

// renameStorageFolders runs a pending storage folder rename with the data folder held exclusively. It takes the
// server's shared lock and returns the one to hold afterwards.
func renameStorageFolders(ctx context.Context, cfg *config.Config, d *db.DB, unlock func()) (func(), error) {
	pending, err := legacy.Pending(ctx, d)
	if err != nil || !pending {
		return unlock, err
	}
	unlock()
	exclusive, err := lockDataDir(cfg.DataDir, true)
	if err != nil {
		return func() {}, fmt.Errorf("rename the storage folders: %w", err)
	}
	err = legacy.Migrate(ctx, d, cfg.DataDir, logStorageRename)
	exclusive()
	if err != nil {
		return func() {}, err
	}
	return lockDataDir(cfg.DataDir, false)
}

// checkStorageFolders keeps a command off an install whose storage folders are not renamed yet.
func checkStorageFolders(ctx context.Context, d *db.DB) error {
	pending, err := legacy.Pending(ctx, d)
	if err != nil || !pending {
		return err
	}
	return errors.New("the storage folders still have their old name: start the server once, which renames them (preview with: kaliumstorage upgrade -dry-run)")
}

const upgradeUsage = "usage: kaliumstorage [-config FILE] upgrade -dry-run"

// upgradeCmd reports what the next server start would rename. It writes nothing to the database or the storages.
func upgradeCmd(cfgPath string, args []string, out io.Writer) error {
	f := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	dry := f.Bool("dry-run", false, "")
	if err := f.Parse(args); err != nil || !*dry || f.NArg() != 0 {
		return errors.New(upgradeUsage)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("read configuration: %w", err)
	}
	unlock, err := lockDataDir(cfg.DataDir, true)
	if err != nil {
		return err
	}
	defer unlock()
	if cfg.Database.Driver == "sqlite" {
		if _, err := os.Stat(cfg.Database.DSN); err != nil { // opening would create it
			return fmt.Errorf("database: %w", err)
		}
	}
	d, err := db.Open(cfg.Database.Driver, cfg.Database.DSN)
	if err != nil {
		return err
	}
	defer d.Close()
	return legacy.DryRun(context.Background(), d, cfg.DataDir, func(format string, args ...any) {
		fmt.Fprintf(out, format+"\n", args...)
	})
}
