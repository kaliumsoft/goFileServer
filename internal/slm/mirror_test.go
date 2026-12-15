package slm

import (
	"context"
	"strings"
	"testing"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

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
}
