package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TableReport is what MigrateSQLite verified for one table.
type TableReport struct {
	Table  string
	Rows   int64
	Digest string // order-independent content digest, hex
}

var errDryRun = errors.New("dry run")

// MigrateSQLite copies every table of the SQLite database src into dst, a PostgreSQL database that is already
// migrated and holds no data. It runs in one transaction. Before the commit, every table's row count and content
// digest must match the source. With dryRun the transaction is rolled back after verification.
func MigrateSQLite(ctx context.Context, src, dst *DB, dryRun bool) ([]TableReport, error) {
	if src.PG || !dst.PG {
		return nil, errors.New("migration needs a SQLite source and a PostgreSQL target")
	}
	tables, err := sqliteTables(ctx, src)
	if err != nil {
		return nil, err
	}
	var reports []TableReport
	err = dst.InTx(ctx, func(tx *Tx) error {
		var err error
		reports, err = copyTables(ctx, src, tx, tables)
		if err != nil {
			return err
		}
		if dryRun {
			return errDryRun
		}
		return nil
	})
	if errors.Is(err, errDryRun) {
		return reports, nil
	}
	if err != nil {
		return nil, err
	}
	return reports, nil
}

// meta is copied without schema_version: the PostgreSQL schema already has its own version.
var skipRows = map[string]string{"meta": " WHERE k <> 'schema_version'"}

type fk struct{ table, column, ref string }

func sqliteTables(ctx context.Context, src *DB) ([]string, error) {
	rows, err := src.Query(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func copyTables(ctx context.Context, src *DB, tx *Tx, tables []string) ([]TableReport, error) {
	// PostgreSQL column types and foreign keys, from the target schema.
	pgCols := map[string]map[string]string{}
	rows, err := tx.Query(ctx, `SELECT table_name, column_name, data_type FROM information_schema.columns WHERE table_schema = current_schema()`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t, c, dt string
		if err := rows.Scan(&t, &c, &dt); err != nil {
			rows.Close()
			return nil, err
		}
		if pgCols[t] == nil {
			pgCols[t] = map[string]string{}
		}
		pgCols[t][c] = dt
	}
	rows.Close()
	fks, err := pgForeignKeys(ctx, tx)
	if err != nil {
		return nil, err
	}
	order, self, err := copyOrder(tables, fks)
	if err != nil {
		return nil, err
	}
	var reports []TableReport
	for _, t := range order {
		if _, ok := pgCols[t]; !ok {
			return nil, fmt.Errorf("table %s is missing in the PostgreSQL schema", t)
		}
		rep, err := copyTable(ctx, src, tx, t, pgCols[t], self[t])
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", t, err)
		}
		reports = append(reports, rep)
	}
	return reports, nil
}

func pgForeignKeys(ctx context.Context, tx *Tx) ([]fk, error) {
	rows, err := tx.Query(ctx, `SELECT tc.table_name, kcu.column_name, ccu.table_name
FROM information_schema.table_constraints tc
JOIN information_schema.key_column_usage kcu ON tc.constraint_name = kcu.constraint_name AND tc.table_schema = kcu.table_schema
JOIN information_schema.constraint_column_usage ccu ON tc.constraint_name = ccu.constraint_name AND tc.table_schema = ccu.table_schema
WHERE tc.constraint_type = 'FOREIGN KEY' AND tc.table_schema = current_schema()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fk
	for rows.Next() {
		var f fk
		if err := rows.Scan(&f.table, &f.column, &f.ref); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// copyOrder sorts tables so referenced tables come first. Self-references are not ordering edges: their column is
// written as NULL first and filled in by UPDATE afterwards (self[table] holds that column).
func copyOrder(tables []string, fks []fk) ([]string, map[string]string, error) {
	self := map[string]string{}
	deps := map[string]map[string]bool{}
	for _, t := range tables {
		deps[t] = map[string]bool{}
	}
	for _, f := range fks {
		if _, ok := deps[f.table]; !ok {
			continue
		}
		if f.table == f.ref {
			self[f.table] = f.column
			continue
		}
		if _, ok := deps[f.ref]; ok {
			deps[f.table][f.ref] = true
		}
	}
	var order []string
	done := map[string]bool{}
	for len(order) < len(tables) {
		progressed := false
		for _, t := range tables {
			if done[t] {
				continue
			}
			ready := true
			for d := range deps[t] {
				if !done[d] {
					ready = false
					break
				}
			}
			if ready {
				done[t] = true
				order = append(order, t)
				progressed = true
			}
		}
		if !progressed {
			return nil, nil, errors.New("foreign key cycle between tables; cannot order the copy")
		}
	}
	return order, self, nil
}

func copyTable(ctx context.Context, src *DB, tx *Tx, table string, pgCols map[string]string, selfCol string) (TableReport, error) {
	where := skipRows[table]
	srcRows, err := src.Query(ctx, `SELECT * FROM `+quote(table)+where)
	if err != nil {
		return TableReport{}, err
	}
	defer srcRows.Close()
	cols, err := srcRows.Columns()
	if err != nil {
		return TableReport{}, err
	}
	for _, c := range cols {
		if _, ok := pgCols[c]; !ok {
			return TableReport{}, fmt.Errorf("column %s is missing in PostgreSQL", c)
		}
	}
	if err := requireEmpty(ctx, tx, table); err != nil {
		return TableReport{}, err
	}
	batch := max(1, min(500, 60000/len(cols)))
	var srcCount int64
	var srcDigest [32]byte
	var pending [][]any
	var selfIdx = -1
	if selfCol != "" {
		for i, c := range cols {
			if c == selfCol {
				selfIdx = i
			}
		}
	}
	idIdx := -1
	for i, c := range cols {
		if c == "id" {
			idIdx = i
		}
	}
	var selfPairs [][2]any // id, parent: filled in after all rows are in
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		return insertRows(ctx, tx, table, cols, pending)
	}
	for srcRows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := srcRows.Scan(ptrs...); err != nil {
			return TableReport{}, err
		}
		srcCount++
		srcDigest = xorInto(srcDigest, rowHash(vals))
		row := make([]any, len(cols))
		copy(row, vals)
		for i, c := range cols {
			if dt := pgCols[c]; dt == "boolean" {
				if n, ok := row[i].(int64); ok {
					row[i] = n != 0
				}
			}
		}
		if selfIdx >= 0 && row[selfIdx] != nil {
			if idIdx < 0 {
				return TableReport{}, fmt.Errorf("self reference %s needs an id column", selfCol)
			}
			selfPairs = append(selfPairs, [2]any{vals[idIdx], vals[selfIdx]})
			row[selfIdx] = nil
		}
		pending = append(pending, row)
		if len(pending) >= batch {
			if err := flush(); err != nil {
				return TableReport{}, err
			}
			pending = pending[:0]
		}
	}
	if err := srcRows.Err(); err != nil {
		return TableReport{}, err
	}
	if err := flush(); err != nil {
		return TableReport{}, err
	}
	for _, p := range selfPairs {
		if _, err := tx.Exec(ctx, `UPDATE `+quote(table)+` SET `+quote(selfCol)+` = ? WHERE id = ?`, p[1], p[0]); err != nil {
			return TableReport{}, err
		}
	}
	if idIdx >= 0 && (pgCols["id"] == "bigint" || pgCols["id"] == "integer") {
		// Identity columns keep their counter: next value after the highest copied id.
		if _, err := tx.Exec(ctx, `SELECT setval(pg_get_serial_sequence(?, 'id'), COALESCE(MAX(id), 0) + 1, false) FROM `+quote(table), table); err != nil {
			return TableReport{}, err
		}
	}
	dstCount, dstDigest, err := digest(ctx, tx, table, cols, where)
	if err != nil {
		return TableReport{}, err
	}
	srcHex := hex.EncodeToString(srcDigest[:])
	if dstCount != srcCount || dstDigest != srcHex {
		return TableReport{}, fmt.Errorf("verification failed: source %d rows digest %s, target %d rows digest %s",
			srcCount, srcHex, dstCount, dstDigest)
	}
	return TableReport{Table: table, Rows: srcCount, Digest: srcHex}, nil
}

func requireEmpty(ctx context.Context, tx *Tx, table string) error {
	q := `SELECT COUNT(*) FROM ` + quote(table)
	if table == "meta" {
		q += ` WHERE k <> 'schema_version'`
	}
	var n int64
	if err := tx.QueryRow(ctx, q).Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("PostgreSQL %s already has %d rows; the target must be empty", table, n)
	}
	return nil
}

func insertRows(ctx context.Context, tx *Tx, table string, cols []string, rows [][]any) error {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = quote(c)
	}
	var b strings.Builder
	b.WriteString("INSERT INTO " + quote(table) + " (" + strings.Join(quoted, ",") + ") VALUES ")
	args := make([]any, 0, len(rows)*len(cols))
	n := 0
	for r, row := range rows {
		if r > 0 {
			b.WriteString(",")
		}
		b.WriteString("(")
		for i := range cols {
			if i > 0 {
				b.WriteString(",")
			}
			n++
			fmt.Fprintf(&b, "$%d", n)
			args = append(args, row[i])
		}
		b.WriteString(")")
	}
	_, err := tx.Exec(ctx, b.String(), args...)
	return err
}

// digest reads a table back and returns its row count and order-independent digest.
func digest(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (*sql.Rows, error)
}, table string, cols []string, where string) (int64, string, error) {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = quote(c)
	}
	rows, err := q.Query(ctx, `SELECT `+strings.Join(quoted, ",")+` FROM `+quote(table)+where)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	var n int64
	var sum [32]byte
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return 0, "", err
		}
		n++
		sum = xorInto(sum, rowHash(vals))
	}
	return n, hex.EncodeToString(sum[:]), rows.Err()
}

func xorInto(a, b [32]byte) [32]byte {
	for i := range a {
		a[i] ^= b[i]
	}
	return a
}

// rowHash is a canonical hash of one row. Booleans hash like the 0/1 integers SQLite stores them as.
func rowHash(vals []any) [32]byte {
	var b strings.Builder
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			b.WriteString("n;")
		case int64:
			b.WriteString("i" + strconv.FormatInt(x, 10) + ";")
		case bool:
			if x {
				b.WriteString("i1;")
			} else {
				b.WriteString("i0;")
			}
		case float64:
			b.WriteString("f" + strconv.FormatFloat(x, 'g', -1, 64) + ";")
		case string:
			b.WriteString("s" + strconv.Itoa(len(x)) + ":" + x + ";")
		case []byte:
			b.WriteString("b" + hex.EncodeToString(x) + ";")
		case time.Time:
			b.WriteString("t" + x.UTC().Format(time.RFC3339Nano) + ";")
		default:
			b.WriteString(fmt.Sprintf("?%T:%v;", x, x))
		}
	}
	return sha256.Sum256([]byte(b.String()))
}

// quote double-quotes an identifier. Names come from the schema, never from user input.
func quote(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// Initialized reports whether the database already has the schema. SQLite is always treated as initialized.
func (d *DB) Initialized(ctx context.Context) (bool, error) {
	if !d.PG {
		return true, nil
	}
	var ok bool
	err := d.QueryRow(ctx, `SELECT to_regclass('meta') IS NOT NULL`).Scan(&ok)
	return ok, err
}
