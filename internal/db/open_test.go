package db_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"kaliumstorage/internal/db"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestSQLiteOpenErrorExplainsMissingFolder(t *testing.T) {
	t.Chdir(t.TempDir())
	name := filepath.Join("missing", "kaliumstorage.db")
	d, openErr := db.Open("sqlite", name)
	if d != nil {
		d.Close()
		t.Fatal("opened a database in a missing folder")
	}
	var cause *sqlite.Error
	if !errors.As(openErr, &cause) || cause.Code()&0xff != sqlite3.SQLITE_CANTOPEN {
		t.Fatalf("original SQLite error was lost: %v", openErr)
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cannot open SQLite database", strconv.Quote(abs), "parent folder", "write permission", cause.Error()} {
		if !strings.Contains(openErr.Error(), want) {
			t.Errorf("error %q does not explain %q", openErr, want)
		}
	}
	if _, err := os.Stat(filepath.Dir(name)); !os.IsNotExist(err) {
		t.Fatalf("failed open created the missing parent folder: %v", err)
	}
}

func TestSQLiteOpenErrorKeepsInvalidFileDiagnosis(t *testing.T) {
	name := filepath.Join(t.TempDir(), "invalid.db")
	data := strings.Repeat("not a database", 32)
	if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open("sqlite", name)
	if d != nil {
		d.Close()
		t.Fatal("opened an invalid database")
	}
	var cause *sqlite.Error
	if !errors.As(err, &cause) || cause.Code()&0xff != sqlite3.SQLITE_NOTADB {
		t.Fatalf("original SQLite error was lost: %v", err)
	}
	for _, want := range []string{"cannot open SQLite database", strconv.Quote(name), cause.Error()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not explain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "permission") {
		t.Fatalf("invalid database was diagnosed as a permissions problem: %v", err)
	}
	got, err := os.ReadFile(name)
	if err != nil || string(got) != data {
		t.Fatalf("failed open changed the invalid database: %q, %v", got, err)
	}
}
