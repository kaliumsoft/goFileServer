package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

// user apppassword prints a token that logs in as the user, and nothing else is needed.
func TestUserAppPasswordCLI(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	us := &users.Service{DB: d, Files: fs}
	if _, err := us.Create(ctx, "bob", "", "", "bob-password-1", false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := userRun(ctx, us, []string{"apppassword", "bob", "kaliumstorage-sync"}, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimSpace(out.String())
	if len(tok) < 32 {
		t.Fatalf("printed %q", tok)
	}
	if _, ok, _ := us.CheckAppPassword(ctx, "bob", tok); !ok {
		t.Fatal("printed app password does not log in")
	}
	if err := userRun(ctx, us, []string{"apppassword", "nobody"}, strings.NewReader(""), &out); err == nil {
		t.Fatal("unknown user accepted")
	}
}
