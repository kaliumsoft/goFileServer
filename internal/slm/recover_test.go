package slm

import (
	"io"
	"strings"
	"testing"
	"time"
)

// mirrorAndDropSource mirrors docs/a.txt with auto-recover on, then removes the source bytes outside ncclone.
func mirrorAndDropSource(t *testing.T) (mirrorFixture, Policy) {
	t.Helper()
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs", AutoRecover: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Remove(f.ctx, "docs/a.txt"); err != nil {
		t.Fatal(err)
	}
	return f, p
}

func (f mirrorFixture) readSource(t *testing.T, name string) (string, bool) {
	t.Helper()
	rc, err := f.fs.Open(f.ctx, f.source, name)
	if err != nil {
		return "", false
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

func TestAutoRecoverRestoresMissingFile(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.readSource(t, "docs/a.txt"); !ok || got != "hello" {
		t.Fatalf("restored file = %q (exists %v), want \"hello\"", got, ok)
	}
	var events int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_recovery_events WHERE policy_id = ? AND path = ?`, p.ID, "docs/a.txt").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("recovery events = %d, want 1", events)
	}
}

func TestAutoRecoverRefusesReplicaWithWrongChecksum(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&key); err != nil {
		t.Fatal(err)
	}
	replica, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replica.Write(f.ctx, key, strings.NewReader("evil!"), 5, time.Time{}); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.readSource(t, "docs/a.txt"); ok {
		t.Fatal("file restored from a replica that fails its checksum")
	}
	var state string
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_copies WHERE object_key = ? AND storage_id = ?`, key, f.destA).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "quarantined" {
		t.Fatalf("copy state = %q, want quarantined", state)
	}
}

func TestAutoRecoverKeepsFileThatReappeared(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	// Recreate the file outside ncclone, as a user would.
	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Write(f.ctx, "docs/a.txt", strings.NewReader("new"), 3, time.Time{}); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.readSource(t, "docs/a.txt"); got != "new" {
		t.Fatalf("file = %q, want the reappeared \"new\"", got)
	}
}
