package slm

import (
	"slices"
	"testing"
)

func (f tierFixture) placement(t *testing.T, path string) Placement {
	t.Helper()
	e, err := f.fs.Get(f.ctx, f.source, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := FilePlacement(f.ctx, f.d, e)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestFilePlacementOrderedTiers(t *testing.T) {
	defer SetTimeScale(slmTimeScale())
	SetTimeScale(288)
	f := newTier(t, nil)
	f.p.Destinations = []Destination{{StorageID: f.destA, Priority: 10, IdleDays: 1}, {StorageID: f.destB, Priority: 20, IdleDays: 2}}
	p, err := SavePolicy(f.ctx, f.d, f.p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	start := int64(f.count(t, "SELECT tier_since FROM slm_policies"))
	if got := f.placement(t, "a.txt"); got.Current != f.source || got.Tier != 0 || got.Next != f.destA || got.EligibleAt != start+300 {
		t.Fatalf("source: %+v", got)
	}
	f.age(t, 300)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.placement(t, "a.txt"); got.Next != 0 || got.Status != "Move queued or in progress" {
		t.Fatalf("queued: %+v", got)
	}
	f.copy(t)
	if got := f.placement(t, "a.txt"); got.Next != 0 || got.Current != 0 || got.Status == "" {
		t.Fatalf("not released: %+v", got)
	}
	f.pass(t)
	entered := int64(f.count(t, "SELECT entered_at FROM slm_tiered"))
	if got := f.placement(t, "a.txt"); got.Current != f.destA || got.Tier != 1 || got.Next != f.destB || got.EligibleAt != entered+600 || len(got.Mirrors) != 0 {
		t.Fatalf("first tier: %+v", got)
	}
	f.exec(t, "UPDATE slm_tiered SET entered_at=entered_at-120")
	file, err := f.fs.Open(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	last := int64(f.count(t, "SELECT MAX(last_at) FROM slm_access_buckets"))
	if got := f.placement(t, "a.txt"); got.EligibleAt != last+600 || last < entered {
		t.Fatalf("after read: %+v, last read %d", got, last)
	}
	f.age(t, 600)
	f.exec(t, "UPDATE slm_tiered SET entered_at=entered_at-600")
	f.pass(t)
	if got := f.placement(t, "a.txt"); got.Current != f.destB || got.Tier != 2 || got.Next != 0 || got.Status != "Last tier" {
		t.Fatalf("last tier: %+v", got)
	}
}

func TestFilePlacementReplicasAndBlockers(t *testing.T) {
	f := newTier(t, func(p *Policy) { p.PathPrefix, p.MinimumCopies = "docs", 2 })
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "contents", 10)
	f.pass(t)
	const path = "docs/a.txt"
	f.exec(t, `INSERT INTO slm_generations(id,size,sha256,created_at,state,source_storage_id,source_path,source_etag)
		SELECT 100,size,sha256,1,'ready',storage_id,path,etag FROM filecache WHERE storage_id=? AND path=?`, f.source, path)
	f.exec(t, `INSERT INTO slm_generations(id,size,sha256,created_at,state,source_storage_id,source_path,source_etag)
		SELECT 101,size,sha256,1,'ready',source_storage_id,source_path,'stale' FROM slm_generations WHERE id=100`)
	f.exec(t, `INSERT INTO slm_copies(generation_id,storage_id,object_key,object_version,role,state,deleted_at) VALUES
		(100,?,'source','','replica','verified',0),(100,?,'tier','','tier','verified',0),
		(101,?,'stale','','replica','verified',0),(100,?,'bad','','replica','quarantined',0),
		(100,?,'trash','','replica','verified',1)`, f.source, f.destA, f.destB, f.destB, f.destB)
	if got := f.placement(t, path); len(got.Mirrors) != 0 || got.Next != 0 || got.Status != "Not enough verified copies" {
		t.Fatalf("no current mirror: %+v", got)
	}
	f.exec(t, `INSERT INTO slm_copies(generation_id,storage_id,object_key,object_version,role,state) VALUES
		(100,?,'one','','replica','verified'),(100,?,'two','','replica','verified')`, f.destB, f.destB)
	if got := f.placement(t, path); !slices.Equal(got.Mirrors, []int64{f.destB}) || got.Next != f.destA {
		t.Fatalf("mirrored: %+v", got)
	}
	if err := Pin(f.ctx, f.d, f.source, 1, "docs"); err != nil {
		t.Fatal(err)
	}
	if got := f.placement(t, path); got.Next != 0 || got.Status != "Pinned" {
		t.Fatalf("pinned folder: %+v", got)
	}
	if err := SetPolicyEnabled(f.ctx, f.d, f.p.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := f.placement(t, path); got.Next != 0 || got.Status != "Tier policy paused" {
		t.Fatalf("paused: %+v", got)
	}
}
