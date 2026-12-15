package slm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

func TestQueueDeduplicatesClaimsAndRejectsStaleCompletion(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var generation int64
	var storage int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state) VALUES (0, '', 0, 'pending') RETURNING id`).Scan(&generation); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}') RETURNING id`).Scan(&storage)
	}); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	a, err := q.Enqueue(ctx, generation, storage, 1, "copy", "g1:copy:1", "objects/a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.Enqueue(ctx, generation, storage, 1, "copy", "g1:copy:1", "objects/a")
	if err != nil || b.ID != a.ID {
		t.Fatalf("dedupe: a=%+v b=%+v err=%v", a, b, err)
	}
	claimed, err := q.Claim(ctx, "worker-a", time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	if again, err := q.Claim(ctx, "worker-b", time.Minute); err != nil || again != nil {
		t.Fatalf("claimed twice: %+v %v", again, err)
	}
	if err := q.SaveUpload(ctx, claimed.ID, Upload{UploadID: "upload-1", PartSize: 16 << 20}); err != nil {
		t.Fatal(err)
	}
	if err := q.SavePart(ctx, claimed.ID, Part{Number: 1, Offset: 0, Size: 4, ETag: "etag", SHA256: "digest"}); err != nil {
		t.Fatal(err)
	}
	upload, err := q.Upload(ctx, claimed.ID)
	if err != nil || upload.UploadID != "upload-1" {
		t.Fatalf("upload checkpoint: %+v %v", upload, err)
	}
	parts, err := q.Parts(ctx, claimed.ID)
	if err != nil || parts[1].ETag != "etag" {
		t.Fatalf("part checkpoint: %+v %v", parts, err)
	}
	if _, err := d.Exec(ctx, `UPDATE slm_jobs SET lease_until = 0 WHERE id = ?`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := q.Claim(ctx, "worker-b", time.Minute)
	if err != nil || reclaimed == nil || reclaimed.Fence <= claimed.Fence {
		t.Fatalf("reclaim: %+v %v", reclaimed, err)
	}
	if err := q.Complete(ctx, claimed); !errors.Is(err, ErrStaleJob) {
		t.Fatalf("stale completion: %v", err)
	}
	if err := q.Complete(ctx, reclaimed); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerCopiesAndVerifiesReplica(t *testing.T) {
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
	const content = "replica content"
	if _, _, err := fs.Put(ctx, source, "note.txt", strings.NewReader(content), int64(len(content)), 0, ""); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(content))
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (?, ?, 0, 'ready', ?, ?) RETURNING id`, len(content), hex.EncodeToString(digest[:]), source, "note.txt").Scan(&generation)
	}); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	if _, err := q.Enqueue(ctx, generation, destination, 1, "copy", "replica-1", "note-copy.txt"); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "worker"); err != nil || !ok {
		t.Fatalf("run: %v, %v", ok, err)
	}
	f, err := fs.Open(ctx, destination, "note-copy.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies WHERE generation_id = ?`, generation).Scan(&state); err != nil || state != "verified" {
		t.Fatalf("copy state = %q, err = %v", state, err)
	}
	var events int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_manifest_events WHERE generation_id = ?`, generation).Scan(&events); err != nil || events != 1 {
		t.Fatalf("manifest events = %d, err = %v", events, err)
	}
}

func TestCleanupAbandonedSkipsActiveJobs(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var generation, destination int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state) VALUES (0, '', 0, 'ready') RETURNING id`).Scan(&generation); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}') RETURNING id`).Scan(&destination)
	}); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	job, err := q.Enqueue(ctx, generation, destination, 1, "copy", "cleanup-1", "unused")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SaveUpload(ctx, job.ID, Upload{UploadID: "active", PartSize: 16 << 20}); err != nil {
		t.Fatal(err)
	}
	if err := (Worker{Queue: q, Files: mustFiles(t, d)}).CleanupAbandoned(ctx, 0); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_job_uploads`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("active checkpoint count = %d, err = %v", count, err)
	}
}

func mustFiles(t *testing.T, d *db.DB) *files.Service {
	t.Helper()
	f, err := files.New(context.Background(), d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	return f
}

func TestWorkerMultipartLive(t *testing.T) {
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
	content := bytes.Repeat([]byte("slm-multipart\n"), (16<<20)/len("slm-multipart\n")+1)
	if _, _, err := fs.Put(ctx, source, "large.bin", bytes.NewReader(content), int64(len(content)), 0, ""); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (?, ?, 0, 'ready', ?, ?) RETURNING id`, len(content), hex.EncodeToString(digest[:]), source, "large.bin").Scan(&generation)
	}); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	if _, err := q.Enqueue(ctx, generation, destination, 1, "copy", "live-multipart", "slm-test/large.bin"); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "live-worker"); err != nil || !ok {
		t.Fatalf("run: %v, %v", ok, err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies WHERE generation_id = ?`, generation).Scan(&state); err != nil || state != "verified" {
		t.Fatalf("copy state = %q, err = %v", state, err)
	}
	b, err := fs.Backend(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Remove(ctx, "slm-test")
	info, err := b.Stat(ctx, "slm-test/large.bin")
	if err != nil || info.Size != int64(len(content)) {
		t.Fatalf("destination: %+v, %v", info, err)
	}
}
