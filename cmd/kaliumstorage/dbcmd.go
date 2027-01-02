package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/db"
)

const dbUsage = "usage: kaliumstorage -config FILE db migrate-sqlite -from PATH [-dry-run]"

// dbCmd copies a SQLite database into the PostgreSQL database named in the config. The copy is verified (row
// counts and content digests per table) before it is committed. Only then is the SQLite file renamed; with
// -dry-run nothing is committed and nothing is renamed. Stop the server before running it.
func dbCmd(cfgPath string, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "migrate-sqlite" {
		return errors.New(dbUsage)
	}
	fs := flag.NewFlagSet("db migrate-sqlite", flag.ContinueOnError)
	fs.SetOutput(out)
	from := fs.String("from", "", "SQLite database file to copy")
	dry := fs.Bool("dry-run", false, "copy and verify, then roll back and keep the SQLite file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *from == "" {
		return errors.New("-from is required; " + dbUsage)
	}
	if _, err := os.Stat(*from); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if cfg.Database.Driver != "postgres" {
		return fmt.Errorf("config database driver is %q; set it to postgres (the target) first", cfg.Database.Driver)
	}
	ctx := context.Background()
	src, err := db.Open("sqlite", *from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := db.Open("postgres", cfg.Database.DSN)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := dst.Migrate(ctx); err != nil {
		return fmt.Errorf("target schema: %w", err)
	}
	reports, err := db.MigrateSQLite(ctx, src, dst, *dry)
	if err != nil {
		return err
	}
	for _, r := range reports {
		fmt.Fprintf(out, "%-24s %10d rows  digest %s\n", r.Table, r.Rows, r.Digest[:16])
	}
	if *dry {
		fmt.Fprintln(out, "dry run: all tables verified, nothing committed, SQLite file kept")
		return nil
	}
	src.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(*from + suffix); err != nil {
			continue
		}
		if err := os.Rename(*from+suffix, *from+suffix+".migrated-"+time.Now().UTC().Format("20060102-150405")); err != nil {
			return fmt.Errorf("committed to PostgreSQL, but renaming %s failed: %w", *from+suffix, err)
		}
	}
	fmt.Fprintf(out, "committed to PostgreSQL; SQLite file renamed to %s.migrated-*\n", *from)
	return nil
}
