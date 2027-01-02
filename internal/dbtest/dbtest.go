// Package dbtest opens isolated databases for the shared SQLite/PostgreSQL test suite.
package dbtest

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/telemetry"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.opentelemetry.io/otel"
)

// Main initializes and flushes OTLP export when test endpoint variables are set.
func Main(m *testing.M) {
	var exportFailed atomic.Bool
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		exportFailed.Store(true)
		fmt.Fprintln(os.Stderr, err)
	}))
	shutdown, err := telemetry.Setup(context.Background(), telemetry.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	if err := shutdown(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	cancel()
	if exportFailed.Load() {
		code = 1
	}
	os.Exit(code)
}

// Open uses SQLite by default, or a fresh PostgreSQL schema when KALIUMSTORAGE_TEST_PG is set.
// PostgreSQL connections use only that schema; existing tables and other tests stay untouched.
func Open(t *testing.T) *db.DB {
	t.Helper()
	driver, dsn := "sqlite", filepath.Join(t.TempDir(), "test.db")
	if raw := os.Getenv("KALIUMSTORAGE_TEST_PG"); raw != "" {
		driver = "postgres"
		cfg, err := pgx.ParseConfig(raw)
		if err != nil {
			t.Fatal(err)
		}
		admin, err := db.Open(driver, raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { admin.Close() })
		schema := "ks_test_" + rand.Text()
		ident := pgx.Identifier{schema}.Sanitize()
		if _, err := admin.Exec(context.Background(), "CREATE SCHEMA "+ident); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := admin.Exec(ctx, "DROP SCHEMA "+ident+" CASCADE"); err != nil {
				t.Error(err)
			}
		})
		cfg.RuntimeParams["search_path"] = ident
		dsn = stdlib.RegisterConnConfig(cfg)
		t.Cleanup(func() { stdlib.UnregisterConnConfig(dsn) })
	}
	d, err := db.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}
