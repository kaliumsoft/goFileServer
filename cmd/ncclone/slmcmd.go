package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"ncclone/internal/config"
	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/slm"
)

const slmUsage = "usage: ncclone -config FILE slm manifest export -to PATH | slm policy {save|plan|approve} | slm migrate-tier-layout [-apply]"

func slmCmd(cfgPath string, args []string, out io.Writer) error {
	if len(args) == 1 && args[0] == "cleanup-orphans" {
		cfg, err := config.Load(cfgPath)
		if err != nil {
			return err
		}
		d, err := db.Open(cfg.Database.Driver, cfg.Database.DSN)
		if err != nil {
			return err
		}
		defer d.Close()
		if err := d.Migrate(context.Background()); err != nil {
			return err
		}
		n, err := slm.CleanupOrphans(context.Background(), d)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "pruned %d finished orphan jobs\n", n)
		return nil
	}
	if len(args) >= 1 && args[0] == "recover" {
		return slmRecover(args[1:], out)
	}
	if len(args) >= 1 && args[0] == "migrate-tier-layout" {
		return slmMigrateTierLayout(cfgPath, args[1:], out)
	}
	if len(args) >= 1 && args[0] == "policy" {
		return slmPolicy(cfgPath, args[1:], out)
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

func slmMigrateTierLayout(cfgPath string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("slm migrate-tier-layout", flag.ContinueOnError)
	fs.SetOutput(out)
	apply := fs.Bool("apply", false, "move legacy tier objects and update their database keys")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(slmUsage)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	d, err := db.Open(cfg.Database.Driver, cfg.Database.DSN)
	if err != nil {
		return err
	}
	defer d.Close()
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	if !*apply {
		items, err := slm.PlanTierLayout(ctx, d)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "dry run: %d tier layout entries\n", len(items))
		for i, item := range items {
			if i == 10 {
				fmt.Fprintf(out, "... %d more entries\n", len(items)-i)
				break
			}
			fmt.Fprintf(out, "%s -> %s\n", item.OldKey, item.NewKey)
		}
		fmt.Fprintln(out, "stop the server and rerun with -apply to migrate")
		return nil
	}
	svc, err := files.New(ctx, d, cfg.DataDir)
	if err != nil {
		return err
	}
	defer svc.Close()
	n, err := slm.MigrateTierLayout(ctx, d, svc, *apply)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "migrated %d tier layout entries\n", n)
	return nil
}

func slmPolicy(cfgPath string, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: ncclone -config FILE slm policy {save|plan|approve}")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	d, err := db.Open(cfg.Database.Driver, cfg.Database.DSN)
	if err != nil {
		return err
	}
	defer d.Close()
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	switch args[0] {
	case "save":
		fs := flag.NewFlagSet("slm policy save", flag.ContinueOnError)
		fs.SetOutput(out)
		action := fs.String("action", "", "policy action")
		glob := fs.String("glob", "", "filename glob")
		prefix := fs.String("prefix", "", "path prefix")
		destination := fs.Int64("destination-storage-id", 0, "SLM-only destination storage ID")
		destinationPrefix := fs.String("destination-prefix", "", "subdirectory inside destination storage")
		destinationIDs := fs.String("destinations", "", "comma-separated ordered destination storage IDs for tier policies")
		idleDays := fs.String("idle-days", "", "comma-separated tier idle days for each destination")
		size := fs.Int64("size-gte", 0, "minimum size")
		priority := fs.Int("priority", 0, "policy priority")
		grace := fs.Int("grace-days", 14, "tier: days without a read or change before a file moves")
		autoRecover := fs.Bool("auto-recover", false, "restore a mirrored file to its source path when it is missing and its replica verifies")
		trashDays := fs.Int("trash-days", 30, "days to keep copies nothing uses any more; -1 none, 0 for good")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *action == "" {
			return errors.New("-action is required")
		}
		policy := slm.Policy{Action: *action, Glob: *glob, PathPrefix: *prefix, DestinationID: *destination, DestinationPrefix: *destinationPrefix, SizeGTE: *size, Priority: *priority, GraceDays: *grace, AutoRecover: *autoRecover, TrashDays: *trashDays}
		if *destinationIDs != "" {
			ids, waits := strings.Split(*destinationIDs, ","), []string(nil)
			if *idleDays != "" {
				waits = strings.Split(*idleDays, ",")
				if len(waits) != len(ids) {
					return errors.New("-idle-days must have one value per -destinations entry")
				}
			}
			for i, raw := range ids {
				id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
				if err != nil || id <= 0 {
					return errors.New("-destinations must contain positive storage IDs")
				}
				dst := slm.Destination{StorageID: id, Priority: i + 1}
				if len(waits) > 0 {
					if dst.IdleDays, err = strconv.Atoi(strings.TrimSpace(waits[i])); err != nil || dst.IdleDays <= 0 {
						return errors.New("-idle-days must contain positive integers")
					}
				}
				policy.Destinations = append(policy.Destinations, dst)
			}
		}
		p, err := slm.SavePolicy(ctx, d, policy)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "policy %d revision %d saved\n", p.ID, p.Revision)
		return nil
	case "plan":
		fs := flag.NewFlagSet("slm policy plan", flag.ContinueOnError)
		fs.SetOutput(out)
		id := fs.Int64("policy", 0, "policy ID")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		p, err := slm.LoadPolicy(ctx, d, *id)
		if err != nil {
			return err
		}
		entries, err := slmEntries(ctx, d)
		if err != nil {
			return err
		}
		plan, err := slm.CreatePlan(ctx, d, p, entries)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "plan %d policy %d revision %d decisions %d digest %s\n", plan.ID, plan.PolicyID, plan.PolicyRevision, len(plan.Decisions), plan.ScopeDigest)
		return nil
	case "approve":
		fs := flag.NewFlagSet("slm policy approve", flag.ContinueOnError)
		fs.SetOutput(out)
		planID := fs.Int64("plan", 0, "plan ID")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var policyID int64
		if err := d.QueryRow(ctx, `SELECT policy_id FROM slm_plans WHERE id = ?`, *planID).Scan(&policyID); err != nil {
			return err
		}
		p, err := slm.LoadPolicy(ctx, d, policyID)
		if err != nil {
			return err
		}
		entries, err := slmEntries(ctx, d)
		if err != nil {
			return err
		}
		if err := slm.ApprovePlan(ctx, d, *planID, p, entries, 0); err != nil {
			return err
		}
		if err := slm.EnqueueApprovedPlan(ctx, d, *planID); err != nil {
			return err
		}
		fmt.Fprintln(out, "policy plan approved")
		return nil
	default:
		return errors.New("usage: ncclone -config FILE slm policy {save|plan|approve}")
	}
}

func slmEntries(ctx context.Context, d *db.DB) ([]files.Entry, error) {
	rows, err := d.Query(ctx, `SELECT id, storage_id, path, is_dir, size FROM filecache WHERE is_dir = FALSE AND storage_id NOT IN (SELECT id FROM storages WHERE kind = 'removed') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []files.Entry
	for rows.Next() {
		var e files.Entry
		if err := rows.Scan(&e.ID, &e.StorageID, &e.Path, &e.IsDir, &e.Size); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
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
