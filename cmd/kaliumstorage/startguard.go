package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/db"
)

// guardPostgresStart refuses to set up an empty PostgreSQL database while a SQLite database sits in the data folder.
// Otherwise the first start would create a second, empty database and split the data. Migrate with
// `db migrate-sqlite` instead.
func guardPostgresStart(ctx context.Context, cfg *config.Config, d *db.DB) error {
	if cfg.Database.Driver != "postgres" {
		return nil
	}
	sqlitePath, _, err := config.SQLiteFile(cfg.DataDir)
	if err != nil {
		return err
	}
	if _, err := os.Stat(sqlitePath); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	initialized, err := d.Initialized(ctx)
	if err != nil {
		return err
	}
	if initialized {
		return nil
	}
	return fmt.Errorf("PostgreSQL is empty and %s exists; not writing to PostgreSQL. Migrate first: kaliumstorage -config FILE db migrate-sqlite -from %s", sqlitePath, sqlitePath)
}
