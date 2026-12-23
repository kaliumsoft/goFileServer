package slm

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

func TestTierSchedulerLiveS3(t *testing.T) {
	configJSON := os.Getenv("NCCLONE_TEST_S3")
	if configJSON == "" {
		t.Skip("NCCLONE_TEST_S3 not set")
	}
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
	var source, destination int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		source, err = fs.CreateLocal(ctx, tx, "source")
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('s3', ?) RETURNING id`, configJSON).Scan(&destination)
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fs.Put(ctx, source, "policy.txt", strings.NewReader("policy"), 6, 10, ""); err != nil {
		t.Fatal(err)
	}
	e, err := fs.Get(ctx, source, "policy.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := (TierScheduler{DB: d, Destination: destination, PolicyRevision: 14}).Schedule(ctx, e); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: Queue{DB: d}, Files: fs}).RunOnce(ctx, "live-tier-worker"); err != nil || !ok {
		t.Fatalf("tier worker: %v, %v", ok, err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies`).Scan(&state); err != nil || state != "verified" {
		t.Fatalf("copy state = %q, err=%v", state, err)
	}
	b, err := fs.Backend(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	var key string
	if err := d.QueryRow(ctx, `SELECT object_key FROM slm_copies`).Scan(&key); err != nil {
		t.Fatal(err)
	}
	defer b.Remove(ctx, key)
	info, err := b.Stat(ctx, key)
	if err != nil || info.Size != 6 {
		t.Fatalf("destination: %+v, %v", info, err)
	}
}

func TestMirrorSchedulerEnqueuesConfiguredDestinations(t *testing.T) {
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
	var source, destination int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		source, err = fs.CreateLocal(ctx, tx, "source")
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}') RETURNING id`).Scan(&destination)
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fs.Put(ctx, source, "note.txt", strings.NewReader("data"), 4, 10, ""); err != nil {
		t.Fatal(err)
	}
	e, err := fs.Get(ctx, source, "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := (MirrorScheduler{DB: d, Destinations: []int64{destination}, PolicyRevision: 7}).Schedule(ctx, e); err != nil {
		t.Fatal(err)
	}
	var action, key string
	if err := d.QueryRow(ctx, `SELECT action, dedupe_key FROM slm_jobs`).Scan(&action, &key); err != nil || action != "copy" {
		t.Fatalf("job: %q %q, err=%v", action, key, err)
	}
	if key == "" {
		t.Fatal("empty dedupe key")
	}
	if ok, err := (Worker{Queue: Queue{DB: d}, Files: fs}).RunOnce(ctx, "mirror-worker"); err != nil || !ok {
		t.Fatalf("worker: %v, %v", ok, err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies`).Scan(&state); err != nil || state != "verified" {
		t.Fatalf("copy state = %q, err = %v", state, err)
	}
	if err := (TierScheduler{DB: d, Destination: destination, PolicyRevision: 8}).Schedule(ctx, e); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: Queue{DB: d}, Files: fs}).RunOnce(ctx, "tier-worker"); err != nil || !ok {
		t.Fatalf("tier worker: %v, %v", ok, err)
	}
	var tierAction string
	if err := d.QueryRow(ctx, `SELECT action FROM slm_jobs WHERE action = 'tier'`).Scan(&tierAction); err != nil || tierAction != "tier" {
		t.Fatalf("tier job = %q, err = %v", tierAction, err)
	}
}

func TestMirrorBacklogRecoversWithoutBlockingPrimaryReads(t *testing.T) {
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
	var source, destination int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		source, err = fs.CreateLocal(ctx, tx, "source")
		if err != nil {
			return err
		}
		destination, err = fs.CreateLocal(ctx, tx, "destination")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fs.Put(ctx, source, "primary.txt", strings.NewReader("still available"), 15, 0, ""); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (4, '', 0, 'ready', ?, 'late.txt') RETURNING id`, source).Scan(&generation)
	}); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	if _, err := q.Enqueue(ctx, generation, destination, 1, "copy", "backlog-1", "late-copy.txt"); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "worker"); !ok || err == nil {
		t.Fatalf("failed mirror: ok=%v err=%v", ok, err)
	}
	f, err := fs.Open(ctx, source, "primary.txt")
	if err != nil {
		t.Fatal(err)
	}
	primary, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(primary) != "still available" {
		t.Fatalf("primary read after mirror failure: %q, %v", primary, err)
	}
	if _, _, err := fs.Put(ctx, source, "late.txt", strings.NewReader("data"), 4, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `UPDATE slm_jobs SET next_run = 0 WHERE dedupe_key = 'backlog-1'`); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "worker"); err != nil || !ok {
		t.Fatalf("recovered mirror: ok=%v err=%v", ok, err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies WHERE generation_id = ?`, generation).Scan(&state); err != nil || state != "verified" {
		t.Fatalf("recovered copy state = %q, err = %v", state, err)
	}
}
