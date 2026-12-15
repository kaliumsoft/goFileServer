package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"ncclone/internal/config"
	"ncclone/internal/db"
	"ncclone/internal/slm"
)

const slmUsage = "usage: ncclone -config FILE slm manifest export -to PATH"

func slmCmd(cfgPath string, args []string, out io.Writer) error {
	if len(args) >= 1 && args[0] == "recover" {
		return slmRecover(args[1:], out)
	}
	if len(args) < 2 || args[0] != "manifest" || args[1] != "export" {
		return errors.New(slmUsage)
	}
	fs := flag.NewFlagSet("slm manifest export", flag.ContinueOnError)
	fs.SetOutput(out)
	to := fs.String("to", "", "output recovery manifest path")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if *to == "" {
		return errors.New("-to is required; " + slmUsage)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return err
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
	if err := slm.WriteSnapshot(ctx, d, *to); err != nil {
		return fmt.Errorf("write SLM recovery manifest: %w", err)
	}
	fmt.Fprintln(out, "SLM recovery manifest written:", *to)
	return nil
}

func slmRecover(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("slm recover", flag.ContinueOnError)
	fs.SetOutput(out)
	manifest := fs.String("manifest", "", "recovery manifest path")
	output := fs.String("output", "", "empty SQLite output database path")
	dryRun := fs.Bool("dry-run", false, "validate without writing the output database")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *manifest == "" || *output == "" {
		return errors.New("-manifest and -output are required; usage: ncclone slm recover -manifest PATH -output PATH [-dry-run]")
	}
	snapshot, err := slm.ReadSnapshot(*manifest)
	if err != nil {
		return fmt.Errorf("read recovery manifest: %w", err)
	}
	fmt.Fprintf(out, "validated SLM manifest: %d generations, %d copies, %d events\n", len(snapshot.Generations), len(snapshot.Copies), len(snapshot.Events))
	if *dryRun {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(*output), 0o750); err != nil {
		return err
	}
	d, err := db.Open("sqlite", *output)
	if err != nil {
		return err
	}
	defer d.Close()
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	var users, files int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&users); err != nil {
		return err
	}
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM filecache`).Scan(&files); err != nil {
		return err
	}
	if users != 0 || files != 0 {
		return fmt.Errorf("recovery output is not empty: %d users, %d files", users, files)
	}
	if err := slm.RestoreSnapshot(ctx, d, snapshot); err != nil {
		return fmt.Errorf("restore recovery manifest: %w", err)
	}
	fmt.Fprintln(out, "recovery metadata written:", *output)
	return nil
}
