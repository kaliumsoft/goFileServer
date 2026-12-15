package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"ncclone/internal/config"
	"ncclone/internal/db"
	"ncclone/internal/slm"
)

const slmUsage = "usage: ncclone -config FILE slm manifest export -to PATH"

func slmCmd(cfgPath string, args []string, out io.Writer) error {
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
