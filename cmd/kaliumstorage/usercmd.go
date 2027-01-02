package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/db"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

const userUsage = `usage: kaliumstorage [-config file] user <command>
  list
  add <name> [admin]       new account (admin: also administrator)
  passwd <name>            set a new password (also works for the admin when locked out)
  apppassword <name> [label]  new app password for a client, printed once (label default kaliumstorage-sync)
  delete <name>
  enable <name> | disable <name>
  admin <name> on|off
Password: env KALIUMSTORAGE_PASSWORD, else the first line of stdin (visible while typing on a terminal).
Works with the server stopped or running: it talks to the same database. Deleting a user keeps their files.`

// offline opens the database from the config (creating the data dir and migrating on a fresh install)
// and runs fn on the services, so the commands need no running server and work with one too.
func offline(cfgPath string, fn func(ctx context.Context, us *users.Service, vs *vfs.Service) error) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("read configuration: %w", err)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data folder %q; check data_dir and folder permissions: %w", cfg.DataDir, err)
	}
	d, err := db.Open(cfg.Database.Driver, cfg.Database.DSN)
	if err != nil {
		return err
	}
	defer d.Close()
	ctx := context.Background()
	if err := guardPostgresStart(ctx, cfg, d); err != nil {
		return err
	}
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	if err := checkStorageFolders(ctx, d); err != nil {
		return err
	}
	fs, err := files.New(ctx, d, cfg.DataDir)
	if err != nil {
		return err
	}
	defer fs.Close()
	us := &users.Service{DB: d, Files: fs}
	return fn(ctx, us, vfs.New(fs, us))
}

// userCmd manages accounts straight in the database.
func userCmd(cfgPath string, args []string, in io.Reader, out io.Writer) error {
	if err := validateUserArgs(args); err != nil {
		return err
	}
	return offline(cfgPath, func(ctx context.Context, us *users.Service, _ *vfs.Service) error {
		return userRun(ctx, us, args, in, out)
	})
}

func userRun(ctx context.Context, us *users.Service, args []string, in io.Reader, out io.Writer) error {
	if err := validateUserArgs(args); err != nil {
		return err
	}
	cmd, rest := args[0], args[1:]
	if cmd == "list" {
		all, err := us.List(ctx)
		for _, u := range all {
			fmt.Fprintf(out, "%s\tadmin=%t\tdisabled=%t\t%s\n", u.Username, u.IsAdmin, u.Disabled, u.Email)
		}
		return err
	}
	name := rest[0]
	if cmd == "add" {
		pw, err := password(in)
		if err != nil {
			return err
		}
		_, err = us.Create(ctx, name, "", "", pw, len(rest) > 1 && rest[1] == "admin")
		return err
	}
	u, err := us.ByName(ctx, name)
	if err != nil {
		return err
	}
	update := func(admin, disabled bool) error {
		return us.Update(ctx, u.ID, u.DisplayName, u.Email, admin, disabled, u.Quota)
	}
	switch cmd {
	case "passwd":
		pw, err := password(in)
		if err != nil {
			return err
		}
		if err := us.SetPassword(ctx, u.ID, pw); err != nil {
			return err
		}
		return us.RevokeAccess(ctx, u.ID) // signs the account out of every browser and client
	case "apppassword":
		label := "kaliumstorage-sync"
		if len(rest) > 1 && rest[1] != "" {
			label = rest[1]
		}
		tok, err := us.NewAppPassword(ctx, u.ID, label)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, tok)
		return nil
	case "delete":
		return us.Delete(ctx, u.ID)
	case "enable":
		return update(u.LocalAdmin, false)
	case "disable":
		return update(u.LocalAdmin, true)
	case "admin":
		return update(rest[1] == "on", u.Disabled)
	}
	return errors.New(userUsage)
}

func validateUserArgs(args []string) error {
	var message string
	switch {
	case len(args) == 0:
		message = "Choose a user command."
	case args[0] == "list":
		return nil
	case !strings.Contains(" add passwd apppassword delete enable disable admin ", " "+args[0]+" "):
		message = fmt.Sprintf("Unknown user command %q.", args[0])
	case len(args) < 2 || args[1] == "":
		message = fmt.Sprintf("user %s needs a username.", args[0])
	case args[0] == "admin" && (len(args) < 3 || (args[2] != "on" && args[2] != "off")):
		message = "user admin needs on or off after the username."
	default:
		return nil
	}
	return fmt.Errorf("%s\n\n%s", message, userUsage)
}

func password(in io.Reader) (string, error) {
	if pw := config.Env("KALIUMSTORAGE_PASSWORD"); pw != "" {
		return pw, nil
	}
	fmt.Fprint(os.Stderr, "new password: ")
	line, _ := bufio.NewReader(in).ReadString('\n') // a last line without newline still counts
	pw := strings.TrimRight(line, "\r\n")
	if pw == "" { // an empty password would make an account anyone can enter by username
		return "", errors.New("no password given")
	}
	return pw, nil
}
