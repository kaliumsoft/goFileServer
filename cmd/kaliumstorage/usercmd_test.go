package main

import (
	"bytes"
	"context"
	"kaliumstorage/internal/vfs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

func TestUserCmd(t *testing.T) {
	dir := t.TempDir()
	d := dbtest.Open(t)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	us := &users.Service{DB: d, Files: fs}
	run := func(pw string, args ...string) (string, error) {
		var out bytes.Buffer
		err := userRun(ctx, us, args, strings.NewReader(pw+"\n"), &out)
		return out.String(), err
	}
	if _, err := run("first-password-1", "add", "admin", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("first-password-1", "add", "bob"); err != nil {
		t.Fatal(err)
	}
	// The offline reset: lock the admin out, then recover.
	if _, err := run("second-password-2", "passwd", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := us.CheckPassword(ctx, "admin", "second-password-2"); !ok {
		t.Fatal("reset password does not log in")
	}
	if _, err := run("short", "passwd", "admin"); err == nil {
		t.Fatal("weak password accepted")
	}
	if _, err := run("", "disable", "admin"); err == nil {
		t.Fatal("disabled the last admin")
	}
	if _, err := run("", "disable", "bob"); err != nil {
		t.Fatal(err)
	}
	if out, _ := run("", "list"); !strings.Contains(out, "bob\tadmin=false\tdisabled=true") {
		t.Fatalf("list: %q", out)
	}
	if _, err := run("", "delete", "nobody"); err == nil {
		t.Fatal("deleted unknown user")
	}
	if _, err := run("", "delete", "bob"); err != nil {
		t.Fatal(err)
	}
}

func TestMountCmd(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	data := filepath.Join(dir, "data")
	shared := filepath.Join(dir, "shared")
	if err := os.MkdirAll(filepath.Join(shared, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("base_url: http://localhost\ndata_dir: "+strconv.Quote(data)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := offline(cfg, func(ctx context.Context, _ *users.Service, vs *vfs.Service) error {
		if err := vs.AddMount(ctx, "Team", shared, "all", "", false, false); err != nil {
			return err
		}
		if err := mountRun(ctx, vs, []string{"list"}, &out); err != nil || !strings.Contains(out.String(), "\tTeam\teveryone\tread-write\t"+shared) {
			t.Fatalf("list: %q %v", out.String(), err)
		}
		out.Reset()
		if err := mountRun(ctx, vs, []string{"rescan"}, &out); err != nil || out.String() != "2 folders read\n" {
			t.Fatalf("rescan: %q %v", out.String(), err)
		}
		if err := mountRun(ctx, vs, []string{"rescan", "x"}, &out); err == nil {
			t.Fatal("bad id accepted")
		}
		if err := mountRun(ctx, vs, []string{"rescan", "999"}, &out); err == nil {
			t.Fatal("unknown mount rescanned")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUserDisableKeepsSignInAdminTemporary(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	us := &users.Service{DB: d, Files: fs}
	u, err := us.ProvisionOIDC(ctx, "idp", "bob", users.OIDCProfile{Username: "bob"}, nil, true)
	if err != nil || !u.IsAdmin {
		t.Fatalf("no temporary admin: %+v, %v", u, err)
	}
	for _, cmd := range []string{"disable", "enable"} {
		if err := userRun(ctx, us, []string{cmd, u.Username}, strings.NewReader(""), &bytes.Buffer{}); err != nil {
			t.Fatal(cmd, err)
		}
		got, err := us.ByID(ctx, u.ID)
		if err != nil || got.LocalAdmin {
			t.Fatalf("after %s: admin right stored as local: %+v, %v", cmd, got, err)
		}
	}
}
