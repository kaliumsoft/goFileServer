package slm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
	if err := w.sampleReplica(f.ctx, copyID); err != nil {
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
	if err := w.sampleReplica(f.ctx, copyID); err != nil {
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
	if err := (Worker{Queue: Queue{DB: f.d}, Files: f.fs}).checkDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("copy of a disabled policy was sampled: verified=%d", n)
	}
}

// A bucket that answers 404 to everything says nothing about one object, so the copy must stay.
func TestSampleReplicaKeepsCopyWhenBucketIsMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`<Error><Code>NoSuchBucket</Code></Error>`))
	}))
	defer srv.Close()
	f := newMirrorFixture(t)
	f.put(t, "sample", "data", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	cfg := `{"Endpoint":"` + strings.TrimPrefix(srv.URL, "http://") + `","Bucket":"photos","AccessKey":"a","SecretKey":"b","PathStyle":true,"Region":"us-east-1"}`
	if _, err := f.d.Exec(f.ctx, `UPDATE storages SET kind = 's3', config = ? WHERE id = ?`, cfg, f.destA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at = 0"); err != nil {
		t.Fatal(err)
	}
	// A new files service: the fixture's one has the local backend cached.
	w := Worker{Queue: Queue{DB: f.d}, Files: mustFiles(t, f.d)}
	ids, err := w.dueReplicas(f.ctx)
	if err != nil || len(ids) == 0 {
		t.Fatalf("no copy is due: %v, %v", ids, err)
	}
	if err := w.sampleReplica(f.ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	if n := f.verifiedCopies(t, f.destA); n != 1 {
		t.Fatalf("verified copies %d, want 1", n)
	}
}
