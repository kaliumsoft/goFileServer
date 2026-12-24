package slm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	type result struct {
		job *Job
		err error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, owner := range []string{"worker-a", "worker-c"} {
		go func() {
			<-start
			job, err := q.Claim(ctx, owner, time.Minute)
			results <- result{job, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || (first.job == nil) == (second.job == nil) {
		t.Fatalf("expected one successful claim: %+v %+v", first, second)
	}
	claimed := first.job
	if claimed == nil {
		claimed = second.job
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

func TestQueueStateSurvivesProcessRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "restart.db")
	open := func() *db.DB {
		d, err := db.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	d := open()
	if err := d.Migrate(ctx); err != nil {
		d.Close()
		t.Fatal(err)
	}
	var generation, storage int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state) VALUES (4, '', 1, 'ready') RETURNING id`).Scan(&generation); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}') RETURNING id`).Scan(&storage)
	}); err != nil {
		d.Close()
		t.Fatal(err)
	}
	q := Queue{DB: d}
	job, err := q.Enqueue(ctx, generation, storage, 1, "copy", "restart:copy", "object")
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	claimed, err := q.Claim(ctx, "worker-a", time.Minute)
	if err != nil || claimed == nil {
		d.Close()
		t.Fatalf("claim before restart: %+v %v", claimed, err)
	}
	if err := q.SaveUpload(ctx, job.ID, Upload{UploadID: "upload-1", PartSize: 16 << 20}); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := q.SavePart(ctx, job.ID, Part{Number: 1, Offset: 0, Size: 4, ETag: "etag-1", SHA256: "hash-1"}); err != nil {
		d.Close()
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d = open()
	q = Queue{DB: d}
	defer d.Close()
	var upload Upload
	upload, err = q.Upload(ctx, job.ID)
	if err != nil || upload.UploadID != "upload-1" || upload.PartSize != 16<<20 {
		t.Fatalf("upload checkpoint after restart: %+v %v", upload, err)
	}
	parts, err := q.Parts(ctx, job.ID)
	if err != nil || len(parts) != 1 || parts[1].ETag != "etag-1" {
		t.Fatalf("part checkpoint after restart: %+v %v", parts, err)
	}
	if _, err := d.Exec(ctx, `UPDATE slm_jobs SET lease_until = 0 WHERE id = ?`, job.ID); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := q.Claim(ctx, "worker-b", time.Minute)
	if err != nil || reclaimed == nil || reclaimed.Fence != claimed.Fence+1 {
		t.Fatalf("reclaim after restart: %+v %v", reclaimed, err)
	}
	if err := q.Complete(ctx, claimed); !errors.Is(err, ErrStaleJob) {
		t.Fatalf("old worker completed after restart: %v", err)
	}
	if err := q.Complete(ctx, reclaimed); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d = open()
	defer d.Close()
	q = Queue{DB: d}
	if next, err := q.Claim(ctx, "worker-c", time.Minute); err != nil || next != nil {
		t.Fatalf("completed job became claimable after second restart: %+v %v", next, err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_jobs WHERE id = ?`, job.ID).Scan(&state); err != nil || state != StateDone {
		t.Fatalf("final state = %q, err=%v", state, err)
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
	if _, err := q.Enqueue(ctx, generation, destination, 1, "tier", "replica-1", "note-copy.txt"); err != nil {
		t.Fatal(err)
	}
	backend, err := fs.Backend(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Write(ctx, "note-copy.txt", strings.NewReader("orphaned bytes"), int64(len("orphaned bytes")), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "worker"); err != nil || !ok {
		t.Fatalf("run: %v, %v", ok, err)
	}
	f, err := fs.Open(ctx, destination, "note-copy.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(got) != content {
		t.Fatalf("recovered content = %q, err=%v", got, err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies WHERE generation_id = ?`, generation).Scan(&state); err != nil || state != "verified" {
		t.Fatalf("copy state = %q, err = %v", state, err)
	}
	var events int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_manifest_events WHERE generation_id = ?`, generation).Scan(&events); err != nil || events != 1 {
		t.Fatalf("manifest events = %d, err = %v", events, err)
	}
}

func TestWorkerRefusesCorruptSourceAndRetriesAfterRepair(t *testing.T) {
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
	const expected = "trusted source"
	digest := sha256.Sum256([]byte(expected))
	if _, _, err := fs.Put(ctx, source, "payload", strings.NewReader(expected), int64(len(expected)), 0, ""); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (?, ?, 1, 'ready', ?, 'payload') RETURNING id`, len(expected), hex.EncodeToString(digest[:]), source).Scan(&generation)
	}); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	if _, err := q.Enqueue(ctx, generation, destination, 1, "copy", "corrupt-source", "payload-copy"); err != nil {
		t.Fatal(err)
	}
	sourceBackend, err := fs.Backend(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sourceBackend.Write(ctx, "payload", strings.NewReader("corrupted source"), int64(len("corrupted source")), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "worker"); !ok || err == nil {
		t.Fatalf("corrupt source accepted: ok=%v err=%v", ok, err)
	}
	var copies int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies WHERE generation_id = ?`, generation).Scan(&copies); err != nil || copies != 0 {
		t.Fatalf("corrupt source published copy=%d err=%v", copies, err)
	}
	if _, err := d.Exec(ctx, `UPDATE slm_jobs SET next_run = 0 WHERE dedupe_key = 'corrupt-source'`); err != nil {
		t.Fatal(err)
	}
	if _, err := sourceBackend.Write(ctx, "payload", strings.NewReader(expected), int64(len(expected)), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "worker"); err != nil || !ok {
		t.Fatalf("repaired source retry: ok=%v err=%v", ok, err)
	}
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies WHERE generation_id = ?`, generation).Scan(&copies); err != nil || copies != 1 {
		t.Fatalf("repaired source copy=%d err=%v", copies, err)
	}
}

func TestWorkerRepairsQuarantinedReplica(t *testing.T) {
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
		source, err = fs.CreateLocal(ctx, tx, "repair-source")
		if err != nil {
			return err
		}
		destination, err = fs.CreateLocal(ctx, tx, "repair-destination")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const content = "repair me"
	if _, _, err := fs.Put(ctx, source, "payload", strings.NewReader(content), int64(len(content)), 0, ""); err != nil {
		t.Fatal(err)
	}
	be, err := fs.Backend(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	if err := be.Mkdir(ctx, "repair"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.Write(ctx, "repair/object", strings.NewReader("bad bytes"), 9, time.Time{}); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(content))
	var generation, copyID int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (?, ?, 1, 'ready', ?, 'payload') RETURNING id`, len(content), hex.EncodeToString(digest[:]), source).Scan(&generation); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
			VALUES (?, ?, 'repair/object', '', 'replica', 'quarantined', 1, 'sha256-readback') RETURNING id`, generation, destination).Scan(&copyID)
	}); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	if err := q.RepairQuarantined(ctx); err != nil {
		t.Fatal(err)
	}
	var jobs int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_jobs WHERE dedupe_key = ?`, fmt.Sprintf("slm-repair:%d", copyID)).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("repair jobs = %d, err=%v", jobs, err)
	}
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "repair-worker"); err != nil || !ok {
		t.Fatalf("repair run: ok=%v err=%v", ok, err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies WHERE id = ?`, copyID).Scan(&state); err != nil || state != "verified" {
		t.Fatalf("repaired state = %q, err=%v", state, err)
	}
	f, err := fs.Open(ctx, destination, "repair/object")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(got) != content {
		t.Fatalf("repaired bytes = %q, err=%v", got, err)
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

func TestWorkerLiveS3AfterDatabaseRestart(t *testing.T) {
	configJSON := os.Getenv("NCCLONE_TEST_S3")
	if configJSON == "" {
		t.Skip("NCCLONE_TEST_S3 not set")
	}
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "restart.db")
	dataDir := t.TempDir()
	d, err := db.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(ctx); err != nil {
		d.Close()
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, dataDir)
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	var source, destination int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		source, err = fs.CreateLocal(ctx, tx, "source")
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('s3', ?) RETURNING id`, configJSON).Scan(&destination)
	}); err != nil {
		fs.Close()
		d.Close()
		t.Fatal(err)
	}
	if _, _, err := fs.Put(ctx, source, "restart.txt", bytes.NewBufferString("restart"), 7, 0, ""); err != nil {
		fs.Close()
		d.Close()
		t.Fatal(err)
	}
	var generation int64
	digest := sha256.Sum256([]byte("restart"))
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (7, ?, 0, 'ready', ?, 'restart.txt') RETURNING id`, hex.EncodeToString(digest[:]), source).Scan(&generation)
	}); err != nil {
		fs.Close()
		d.Close()
		t.Fatal(err)
	}
	q := Queue{DB: d}
	if _, err := q.Enqueue(ctx, generation, destination, 1, "copy", "live-restart", "slm-test/restart.txt"); err != nil {
		fs.Close()
		d.Close()
		t.Fatal(err)
	}
	fs.Close()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d, err = db.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fs, err = files.New(ctx, d, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	if ok, err := (Worker{Queue: Queue{DB: d}, Files: fs}).RunOnce(ctx, "live-restart-worker"); err != nil || !ok {
		t.Fatalf("run after restart: %v, %v", ok, err)
	}
	b, err := fs.Backend(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Remove(ctx, "slm-test")
	info, err := b.Stat(ctx, "slm-test/restart.txt")
	if err != nil || info.Size != 7 {
		t.Fatalf("destination after restart: %+v, %v", info, err)
	}
}

func TestWorkerLiveS3OutagesRemainRetryable(t *testing.T) {
	raw := os.Getenv("NCCLONE_TEST_S3")
	if raw == "" {
		t.Skip("NCCLONE_TEST_S3 not set")
	}
	var base map[string]any
	if err := json.Unmarshal([]byte(raw), &base); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(map[string]any){
		"credential-denial":    func(c map[string]any) { c["SecretKey"] = "intentionally-invalid" },
		"network-interruption": func(c map[string]any) { c["Endpoint"], c["UseSSL"] = "127.0.0.1:1", false },
	} {
		t.Run(name, func(t *testing.T) {
			config := map[string]any{}
			for k, v := range base {
				config[k] = v
			}
			mutate(config)
			configJSON, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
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
				return tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('s3', ?) RETURNING id`, string(configJSON)).Scan(&destination)
			}); err != nil {
				t.Fatal(err)
			}
			const content = "outage source"
			if _, _, err := fs.Put(ctx, source, "payload", strings.NewReader(content), int64(len(content)), 0, ""); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256([]byte(content))
			var generation int64
			if err := d.InTx(ctx, func(tx *db.Tx) error {
				return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
					VALUES (?, ?, 1, 'ready', ?, 'payload') RETURNING id`, len(content), hex.EncodeToString(digest[:]), source).Scan(&generation)
			}); err != nil {
				t.Fatal(err)
			}
			q := Queue{DB: d}
			if _, err := q.Enqueue(ctx, generation, destination, 1, "copy", name, "slm-outage/"+name); err != nil {
				t.Fatal(err)
			}
			if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "outage-worker"); !ok || err == nil {
				t.Fatalf("outage accepted: ok=%v err=%v", ok, err)
			}
			var state string
			if err := d.QueryRow(ctx, `SELECT state FROM slm_jobs WHERE dedupe_key = ?`, name).Scan(&state); err != nil || state != StatePending {
				t.Fatalf("outage state = %q, err=%v", state, err)
			}
			var copies int
			if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies WHERE generation_id = ?`, generation).Scan(&copies); err != nil || copies != 0 {
				t.Fatalf("outage published copies = %d, err=%v", copies, err)
			}
		})
	}
}

// fillDisk fills the disk of dir with one file. The returned function removes that file.
func fillDisk(t *testing.T, dir string) func() {
	t.Helper()
	name := filepath.Join(dir, "filler")
	filler, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer filler.Close()
	block := make([]byte, 1<<20)
	for {
		if _, err := filler.Write(block); errors.Is(err, syscall.ENOSPC) {
			return func() { os.Remove(name) }
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkerDiskExhaustionLeavesJobRetryable(t *testing.T) {
	root := os.Getenv("NCCLONE_TEST_DISK_DIR")
	if root == "" {
		t.Skip("NCCLONE_TEST_DISK_DIR not set")
	}
	diskRoot, err := os.MkdirTemp(root, "ncclone-disk-full-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(diskRoot)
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
		source, err = fs.CreateLocal(ctx, tx, filepath.Join(diskRoot, "source"))
		if err != nil {
			return err
		}
		destination, err = fs.CreateLocal(ctx, tx, filepath.Join(diskRoot, "destination"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const content = "disk-full source"
	if _, _, err := fs.Put(ctx, source, "payload", strings.NewReader(content), int64(len(content)), 0, ""); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(content))
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (?, ?, 1, 'ready', ?, 'payload') RETURNING id`, len(content), hex.EncodeToString(digest[:]), source).Scan(&generation)
	}); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	if _, err := q.Enqueue(ctx, generation, destination, 1, "copy", "disk-full", "payload-copy"); err != nil {
		t.Fatal(err)
	}
	fillDisk(t, diskRoot)
	if ok, err := (Worker{Queue: q, Files: fs}).RunOnce(ctx, "disk-full-worker"); !ok || err == nil {
		t.Fatalf("disk exhaustion accepted: ok=%v err=%v", ok, err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_jobs WHERE dedupe_key = 'disk-full'`).Scan(&state); err != nil || state != StatePending {
		t.Fatalf("disk exhaustion state = %q, err=%v", state, err)
	}
	var copies int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies WHERE generation_id = ?`, generation).Scan(&copies); err != nil || copies != 0 {
		t.Fatalf("disk exhaustion published copies = %d, err=%v", copies, err)
	}
}

func TestMirrorClaimOrderAndRetry(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", Destinations: []Destination{
		{StorageID: f.destA, Priority: 1, Role: "optional"},
		{StorageID: f.destB, Priority: 2, Role: "required"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var gen int64
	if err := f.d.QueryRow(f.ctx, "INSERT INTO slm_generations(size,sha256,created_at,state) VALUES(0,'',0,'ready') RETURNING id").Scan(&gen); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: f.d}
	for _, id := range []int64{f.destA, f.destB} {
		if _, err := q.EnqueueForPolicy(f.ctx, gen, id, p.Revision, p.ID, "copy", fmt.Sprint(id), "object"); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(query string) {
		t.Helper()
		if _, err := f.d.Exec(f.ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(want int64) *Job {
		t.Helper()
		j, err := q.Claim(f.ctx, "worker", time.Minute)
		if err != nil || want == 0 && j != nil || want != 0 && (j == nil || j.DestinationID != want || j.GenerationID != gen) {
			t.Fatalf("want %d got %+v err %v", want, j, err)
		}
		return j
	}
	exec("UPDATE slm_policies SET enabled=FALSE")
	claim(0)
	exec("UPDATE slm_policies SET enabled=TRUE")
	if err := q.Fail(f.ctx, claim(f.destB), time.Now().Add(time.Hour), "offline"); err != nil {
		t.Fatal(err)
	}
	if j := claim(f.destA); j.Attempts != 1 {
		t.Fatal(j)
	}
	exec("UPDATE slm_jobs SET next_run=0,lease_until=0")
	exec("UPDATE slm_policy_destinations SET role='secondary'")
	claim(f.destA)
	exec("UPDATE slm_jobs SET lease_until=0")
	exec("DELETE FROM slm_policy_destinations WHERE priority=1")
	if j := claim(f.destB); j.Attempts != 2 {
		t.Fatal(j)
	}
	exec("UPDATE slm_jobs SET lease_until=0")
	exec("UPDATE slm_policies SET revision=revision+1")
	claim(0)
}

func TestRepairFromSameGenerationWithoutPrimary(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", Destinations: []Destination{
		{StorageID: f.destA, Priority: 1, Role: "required"},
		{StorageID: f.destB, Priority: 2, Role: "secondary"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT a.object_key FROM slm_copies a JOIN slm_copies b ON a.generation_id=b.generation_id
	WHERE a.storage_id=? AND b.storage_id=?`, f.destA, f.destB).Scan(&key); err != nil {
		t.Fatal(err)
	}
	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Remove(f.ctx, "a.txt"); err != nil {
		t.Fatal(err)
	}
	dst, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	for _, state := range []string{"missing", "quarantined"} {
		if state == "missing" {
			err = dst.Remove(f.ctx, key)
		} else {
			_, err = dst.Write(f.ctx, key, strings.NewReader("wrong"), 5, time.Time{})
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET state=? WHERE storage_id=?", state, f.destA); err != nil {
			t.Fatal(err)
		}
		if ok, err := w.RunOnce(f.ctx, "repair"); err != nil || !ok {
			t.Fatalf("%s repair %v %v", state, ok, err)
		}
		if f.verifiedCopies(t, f.destA) != 1 {
			t.Fatal("missing verified repair")
		}
	}
}

func (q Queue) Enqueue(ctx context.Context, generationID, destinationID, policyRevision int64, action, dedupeKey, objectKey string) (*Job, error) {
	return q.enqueue(ctx, generationID, destinationID, policyRevision, 0, action, dedupeKey, objectKey)
}

func (q Queue) EnqueueForPolicy(ctx context.Context, generationID, destinationID, policyRevision, policyID int64, action, dedupeKey, objectKey string) (*Job, error) {
	return q.enqueue(ctx, generationID, destinationID, policyRevision, policyID, action, dedupeKey, objectKey)
}

func (q Queue) enqueue(ctx context.Context, generationID, destinationID, policyRevision, policyID int64, action, dedupeKey, objectKey string) (*Job, error) {
	now := time.Now().Unix()
	var job Job
	err := q.DB.InTx(ctx, func(tx *db.Tx) error {
		var owner any
		if policyID != 0 {
			owner = policyID
		}
		if _, err := tx.Exec(ctx, `INSERT INTO slm_jobs
			(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, policy_id,destination_prefix)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?,COALESCE((SELECT prefix FROM slm_policy_destinations WHERE policy_id=? AND storage_id=?),''))
			ON CONFLICT (dedupe_key) DO NOTHING`, dedupeKey, generationID, action, destinationID, policyRevision, StatePending, now, objectKey, owner, policyID, destinationID); err != nil {
			return err
		}
		return scanJob(tx.QueryRow(ctx, `SELECT id, dedupe_key, generation_id, action, destination_id,
			policy_revision, state, attempts, next_run, lease_owner, lease_until, fence, checkpoint, last_error, object_key, COALESCE(policy_id, 0), started_at
			FROM slm_jobs WHERE dedupe_key = ?`, dedupeKey), &job)
	})
	if err == nil {
		logJob(ctx, q.DB, job, "SLM job enqueued", "")
	}
	return &job, err
}
