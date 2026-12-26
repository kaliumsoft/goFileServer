package slm

import (
	"strings"
	"testing"
	"time"
)

// A quarantined replica shows on the admin tab with its reason, and discarding it takes it out of the list.
func TestQuarantinedCopyListedAndDiscarded(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "bad", "data", 10)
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
	if _, err := b.Write(f.ctx, key, strings.NewReader("DATA"), 4, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at = 0"); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := w.sampleReplica(f.ctx, copyID); err != nil {
		t.Fatal(err)
	}
	list, err := ListQuarantined(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != copyID || list[0].Reason != "checksum mismatch" || list[0].Good != 0 {
		t.Fatalf("quarantine list: %+v", list)
	}
	if err := DiscardCopy(f.ctx, f.d, copyID); err != nil {
		t.Fatal(err)
	}
	if list, err = ListQuarantined(f.ctx, f.d); err != nil || len(list) != 0 {
		t.Fatalf("after discard: %+v %v", list, err)
	}
}
