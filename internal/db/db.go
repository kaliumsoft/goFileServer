// Package db wraps database/sql for SQLite and PostgreSQL.
// Queries are written with '?' placeholders and rewritten to $n for Postgres.
package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/XSAM/otelsql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"go.opentelemetry.io/otel/attribute"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed schema
var schemaFS embed.FS

type DB struct {
	*sql.DB
	PG bool
}

func Open(driver, dsn string) (*DB, error) {
	var raw *sql.DB
	var err error
	switch driver {
	case "sqlite":
		q := url.Values{}
		q.Add("_pragma", "busy_timeout(10000)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "foreign_keys(1)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Set("_txlock", "immediate") // take the write lock at BEGIN, avoids upgrade deadlocks
		raw, err = traced("sqlite", "file:"+filepath.ToSlash(dsn)+"?"+q.Encode())
	case "postgres":
		raw, err = traced("pgx", dsn)
	default:
		return nil, fmt.Errorf("unknown driver %q", driver)
	}
	if err == nil {
		err = raw.Ping()
	}
	if err != nil {
		if raw != nil {
			raw.Close()
		}
		if driver == "sqlite" {
			name := dsn
			if abs, absErr := filepath.Abs(dsn); absErr == nil {
				name = abs
			}
			hint := ""
			var cause *sqlite.Error
			if errors.As(err, &cause) {
				switch cause.Code() & 0xff {
				case sqlite3.SQLITE_CANTOPEN:
					hint = "; check that the parent folder exists and KaliumStorage has write permission to the database file, its folder and the temporary folder"
				case sqlite3.SQLITE_READONLY:
					hint = "; give KaliumStorage write permission to the database file and its folder"
				}
			}
			err = fmt.Errorf("cannot open SQLite database %q%s: %w", name, hint, err)
		}
		return nil, err
	}
	// Go keeps only 2 idle. No SetMaxOpenConns: vfs.roots queries while holding a connection and could wait forever.
	// When PostgreSQL has no free slot, waitConnector waits for one instead, for a limited time.
	raw.SetMaxIdleConns(16)
	return &DB{DB: raw, PG: driver == "postgres"}, nil
}

// traced opens the database through otelsql: every query becomes a span and the pool reports db.client metrics.
// It costs next to nothing while no OpenTelemetry exporter is configured. Statements are recorded with their '?'
// placeholders and no argument values, so no user data reaches the traces.
func traced(name, dsn string) (*sql.DB, error) {
	system := map[string]string{"sqlite": "sqlite", "pgx": "postgresql"}[name]
	attrs := otelsql.WithAttributes(attribute.String("db.system", system))
	var raw *sql.DB
	var err error
	if name == "pgx" {
		var c driver.Connector
		if c, err = stdlib.GetDefaultDriver().(driver.DriverContext).OpenConnector(dsn); err == nil {
			raw = otelsql.OpenDB(waitConnector{c}, attrs)
		}
	} else {
		raw, err = otelsql.Open(name, dsn, attrs)
	}
	if err != nil {
		return nil, err
	}
	if _, err := otelsql.RegisterDBStatsMetrics(raw, attrs); err != nil {
		raw.Close()
		return nil, err
	}
	return raw, nil
}

// connectWait is how long a new connection waits for a free PostgreSQL slot.
const connectWait = 5 * time.Second

// waitConnector retries a connection PostgreSQL refused with "too many clients already" (53300).
type waitConnector struct{ driver.Connector }

func (c waitConnector) Connect(ctx context.Context) (driver.Conn, error) {
	deadline := time.Now().Add(connectWait)
	for pause := 20 * time.Millisecond; ; pause = min(2*pause, 250*time.Millisecond) {
		conn, err := c.Connector.Connect(ctx)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "53300" || time.Until(deadline) < pause {
			return conn, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), err)
		case <-time.After(pause):
		}
	}
}

// rebind turns ? into $1, $2… for Postgres. Queries never contain literal '?'.
func (d *DB) rebind(q string) string {
	if !d.PG {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (d *DB) Exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	defer observe(time.Now())
	return d.DB.ExecContext(ctx, d.rebind(q), args...)
}
func (d *DB) Query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	defer observe(time.Now())
	return d.DB.QueryContext(ctx, d.rebind(q), args...)
}
func (d *DB) QueryRow(ctx context.Context, q string, args ...any) *sql.Row {
	defer observe(time.Now())
	return d.DB.QueryRowContext(ctx, d.rebind(q), args...)
}

// Tx is a transaction with the same rebinding helpers.
type Tx struct {
	*sql.Tx
	d *DB
}

func (d *DB) InTx(ctx context.Context, fn func(*Tx) error) error {
	t, err := d.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(&Tx{t, d}); err != nil {
		t.Rollback()
		return err
	}
	return t.Commit()
}

// Lock serializes writers on key until the transaction ends.
// SQLite needs nothing: _txlock=immediate already makes write transactions exclusive.
func (t *Tx) Lock(ctx context.Context, key int64) error {
	if !t.d.PG {
		return nil
	}
	_, err := t.Tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, key)
	return err
}

func (t *Tx) Exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	defer observe(time.Now())
	return t.Tx.ExecContext(ctx, t.d.rebind(q), args...)
}
func (t *Tx) Query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	defer observe(time.Now())
	return t.Tx.QueryContext(ctx, t.d.rebind(q), args...)
}
func (t *Tx) QueryRow(ctx context.Context, q string, args ...any) *sql.Row {
	defer observe(time.Now())
	return t.Tx.QueryRowContext(ctx, t.d.rebind(q), args...)
}

// Migrate applies schema/<dialect>/NNN_*.sql files not yet applied, in order.
// migrationLock serializes Migrate across nodes on PostgreSQL: two servers starting together would otherwise both
// apply the same step and the second would fail.
const migrationLock = 0x6e636c6f6e65

// Migrate applies the pending schema files. On PostgreSQL the whole run holds an advisory lock: the lock transaction
// stays open while the migration runs on its own connections, and a second node waits, then finds nothing to do.
func (d *DB) Migrate(ctx context.Context) error {
	if !d.PG {
		return d.migrate(ctx)
	}
	return d.InTx(ctx, func(tx *Tx) error {
		if err := tx.Lock(ctx, migrationLock); err != nil {
			return err
		}
		return d.migrate(ctx)
	})
}

func (d *DB) migrate(ctx context.Context) error {
	dialect := "sqlite"
	if d.PG {
		dialect = "postgres"
	}
	if _, err := d.Exec(ctx, `CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`); err != nil {
		return err
	}
	cur := 0
	var v string
	if err := d.QueryRow(ctx, `SELECT v FROM meta WHERE k = 'schema_version'`).Scan(&v); err == nil {
		if cur, err = strconv.Atoi(v); err != nil {
			return fmt.Errorf("the database has an invalid schema version %q: %w", v, err)
		}
	} else if err != sql.ErrNoRows {
		return err
	}
	files, err := schemaFS.ReadDir("schema/" + dialect)
	if err != nil {
		return err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name() < files[j].Name() })
	number := func(name string) int {
		n, _ := strconv.Atoi(strings.SplitN(name, "_", 2)[0]) // 0, so never applied, without a number
		return n
	}
	// An older program on a newer database can destroy data: it does not know what the newer rows mean.
	if latest := number(files[len(files)-1].Name()); cur > latest {
		return fmt.Errorf("the database has schema version %d, but this program knows only up to %d: start the newer version of KaliumStorage, or restore the database backup made before the update", cur, latest)
	}
	for _, f := range files {
		n := number(f.Name())
		if n <= cur {
			continue
		}
		body, err := schemaFS.ReadFile("schema/" + dialect + "/" + f.Name())
		if err != nil {
			return err
		}
		err = d.InTx(ctx, func(tx *Tx) error {
			// Statements are separated by ';' at line end; schema files contain no other semicolons.
			for _, stmt := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), ";\n") {
				if strings.TrimSpace(stmt) == "" {
					continue
				}
				if _, err := tx.Exec(ctx, stmt); err != nil {
					return fmt.Errorf("%s: %w", f.Name(), err)
				}
			}
			_, err := tx.Exec(ctx, `INSERT INTO meta (k, v) VALUES ('schema_version', ?)
				ON CONFLICT (k) DO UPDATE SET v = excluded.v`, strconv.Itoa(n))
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Meta reads a value from the meta table, creating it with mk() on first use.
func (d *DB) Meta(ctx context.Context, key string, mk func() string) (string, error) {
	var v string
	err := d.QueryRow(ctx, `SELECT v FROM meta WHERE k = ?`, key).Scan(&v)
	if err == nil {
		return v, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	if _, err := d.Exec(ctx, `INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT (k) DO NOTHING`, key, mk()); err != nil {
		return "", err
	}
	return v, d.QueryRow(ctx, `SELECT v FROM meta WHERE k = ?`, key).Scan(&v)
}
