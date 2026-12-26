package slm

import (
	"context"
	"errors"
	"fmt"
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
	page, err := ListQuarantined(f.ctx, f.d, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	list := page.Rows
	if len(list) != 1 || list[0].ID != copyID || list[0].Reason != "checksum mismatch" || list[0].Good != 0 {
		t.Fatalf("quarantine list: %+v", list)
	}
	if err := DiscardCopy(f.ctx, f.d, copyID); err != nil {
		t.Fatal(err)
	}
	if page, err = ListQuarantined(f.ctx, f.d, 0, 0); err != nil || len(page.Rows) != 0 {
		t.Fatalf("after discard: %+v %v", page, err)
	}
}

// quarantinedRows inserts a replica with id 1000 and tier copies with ids 1001 to 999+n.
func quarantinedRows(t *testing.T, f mirrorFixture, n int) {
	t.Helper()
	if _, err := f.d.Exec(f.ctx, `INSERT INTO slm_generations(id,size,sha256,created_at,state,source_storage_id,source_path,source_etag,source_file_id)
		VALUES (900,3,'x',0,'ready',?,'gone.txt','e',0)`, f.destA); err != nil {
		t.Fatal(err)
	}
	for id := 1000; id < 1000+n; id++ {
		role := "tier"
		if id == 1000 {
			role = "replica"
		}
		if _, err := f.d.Exec(f.ctx, `INSERT INTO slm_copies(id,generation_id,storage_id,object_key,object_version,role,state)
			VALUES (?,900,?,?,'',?,'quarantined')`, id, f.destA, fmt.Sprint("k", id), role); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListQuarantinedPages(t *testing.T) {
	f := newMirrorFixture(t)
	if p, err := ListQuarantined(f.ctx, f.d, 3, 0); err != nil || p.Total != 0 || p.Page != 1 || p.Pages != 1 || p.From != 0 || p.To != 0 {
		t.Fatalf("empty list: %+v %v", p, err)
	}
	quarantinedRows(t, f, 5)
	for _, c := range []struct {
		page, size, wantPage, wantSize, from, to int
		first                                    int64
	}{
		{1, 2, 1, 2, 1, 2, 1000},
		{2, 2, 2, 2, 3, 4, 1002},
		{3, 2, 3, 2, 5, 5, 1004},  // the last page is partial
		{99, 2, 3, 2, 5, 5, 1004}, // past the end
		{-1, 0, 1, 50, 1, 5, 1000},
		{1, 1000, 1, 200, 1, 5, 1000},
	} {
		p, err := ListQuarantined(f.ctx, f.d, c.page, c.size)
		if err != nil {
			t.Fatal(err)
		}
		if p.Total != 5 || p.Page != c.wantPage || p.Size != c.wantSize || p.From != c.from || p.To != c.to ||
			len(p.Rows) != c.to-c.from+1 || p.Rows[0].ID != c.first {
			t.Errorf("page %d size %d: %+v", c.page, c.size, p)
		}
	}
}

func TestTierActionsRejectReplica(t *testing.T) {
	f := newMirrorFixture(t)
	quarantinedRows(t, f, 1)
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	for name, act := range map[string]func(context.Context, int64) error{"restore": w.RestoreTierCopy, "discard": w.DiscardTierCopy} {
		if err := act(f.ctx, 1000); !errors.Is(err, errNotQuarantinedTier) {
			t.Errorf("%s of a replica: %v", name, err)
		}
	}
	if p, err := ListQuarantined(f.ctx, f.d, 1, 0); err != nil || p.Total != 1 || p.Rows[0].Tier {
		t.Fatalf("replica row changed: %+v %v", p, err)
	}
}
