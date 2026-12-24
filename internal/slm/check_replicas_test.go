package slm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ncclone/internal/dbtest"
)

// A same-size corruption passes the stat pass; the sampler must quarantine it.
func TestSampleReplicaQuarantinesSameSizeCorruption(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "sample", "data", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&key); err != nil {
		t.Fatal(err)
	}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(f.ctx, key, strings.NewReader("DATA"), 4, time.Time{}); err != nil {
		t.Fatal(err)
	}
	var copyID int64
	if err := f.d.QueryRow(f.ctx, `SELECT id FROM slm_copies WHERE storage_id = ? AND object_key = ?`, f.destA, key).Scan(&copyID); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at = 0"); err != nil { // as if the last check was days ago
		t.Fatal(err)
	}
	if _, err := w.sampleReplica(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_copies WHERE id = ?`, copyID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "quarantined" {
		t.Fatalf("corrupt replica state %q, want quarantined", state)
	}
}

func TestSampleReplicaQuarantinesMissingObject(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "sample", "data", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var key string
	var copyID int64
	if err := f.d.QueryRow(f.ctx, `SELECT id, object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&copyID, &key); err != nil {
		t.Fatal(err)
	}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Remove(f.ctx, key); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at = 0"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.sampleReplica(f.ctx, copyID-1); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_copies WHERE id = ?`, copyID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "quarantined" {
		t.Fatalf("missing replica state %q, want quarantined", state)
	}
}

func TestSampleReplicaSkipsCopiesWithoutLivePolicy(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&key); err != nil {
		t.Fatal(err)
	}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Remove(f.ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, `UPDATE slm_policies SET enabled=FALSE WHERE id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := (Worker{Queue: Queue{DB: f.d}, Files: f.fs}).sampleReplica(f.ctx, 0); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("copy of a disabled policy was sampled: verified=%d", n)
	}
}

// A bucket that answers 404 to everything says nothing about one object, so the copy must stay.
func TestSampleReplicaKeepsCopyWhenBucketIsMissing(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`<Error><Code>NoSuchBucket</Code></Error>`))
	}))
	defer srv.Close()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := `{"Endpoint":"` + strings.TrimPrefix(srv.URL, "http://") + `","Bucket":"photos","AccessKey":"a","SecretKey":"b","PathStyle":true,"Region":"us-east-1"}`
	var sid, g int64
	if err := d.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('s3', ?) RETURNING id`, cfg).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state) VALUES (1, 'aa', 0, 'ready') RETURNING id`).Scan(&g); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method, checked_at) VALUES (?, ?, 'k', '', 'tier', 'verified', 1, 'x', 0)`, g, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := (Worker{Queue: Queue{DB: d}, Files: mustFiles(t, d)}).sampleReplica(ctx, 0); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := d.QueryRow(ctx, `SELECT state FROM slm_copies`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "verified" {
		t.Fatalf("copy state %q, want verified", state)
	}
}
