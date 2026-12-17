package slm

import (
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
