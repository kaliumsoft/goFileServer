package slm

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

type tierFixture struct {
	mirrorFixture
	w Worker
	p Policy
}

func (f tierFixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.d.Exec(f.ctx, q, args...); err != nil {
		t.Fatal(err)
	}
}

func (f tierFixture) count(t *testing.T, q string, args ...any) (n int) {
	t.Helper()
	if err := f.d.QueryRow(f.ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// newTier puts a.txt on the source and approves a tier policy of 10 idle days.
func newTier(t *testing.T, change func(*Policy)) tierFixture {
	t.Helper()
	f := tierFixture{mirrorFixture: newMirrorFixture(t)}
	f.w = Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	f.put(t, "a.txt", "one", 10)
	p := Policy{Action: "tier", DestinationID: f.destA, GraceDays: 10, MinimumCopies: 1, TrashDays: 5}
	if change != nil {
		change(&p)
	}
	p, err := SavePolicy(f.ctx, f.d, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.p = p
	return f
}

// pass runs the tier pass and the copies it queued, then the pass that releases them.
func (f tierFixture) pass(t *testing.T) {
	t.Helper()
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.copy(t)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
}

func (f tierFixture) copy(t *testing.T) {
	t.Helper()
	for {
		ok, err := f.w.RunOnce(f.ctx, "tier-test")
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return
		}
	}
}

// age moves the start of the recording and every known access back by secs.
func (f tierFixture) age(t *testing.T, secs int64) {
	t.Helper()
	f.exec(t, `UPDATE slm_policies SET tier_since = tier_since - ? WHERE tier_since > 0`, secs)
	f.exec(t, `UPDATE slm_access_buckets SET last_at = last_at - ?`, secs)
}

func (f tierFixture) onSource(name string) bool {
	_, err := os.Lstat(filepath.Join(f.fs.DataDir, "source", name))
	return err == nil
}

func (f tierFixture) read(t *testing.T, name string) string {
	t.Helper()
	got, ok := f.readSource(t, name)
	if !ok {
		t.Fatalf("%s is not readable", name)
	}
	return got
}

const tenDays = 10 * 24 * 60 * 60

func TestTierMovesAfterIdleDays(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	if !f.onSource("a.txt") {
		t.Fatal("moved right after approval")
	}
	f.age(t, tenDays-60)
	f.pass(t)
	if !f.onSource("a.txt") {
		t.Fatal("moved before the idle days were over")
	}
	f.age(t, 60) // at least exactly ten days
	f.pass(t)
	if f.onSource("a.txt") || f.read(t, "a.txt") != "one" {
		t.Fatal("not moved after ten idle days")
	}
	p, err := LoadPolicy(f.ctx, f.d, f.p.ID)
	if err != nil || p.Moved != 1 || p.MovedBytes != 3 {
		t.Fatalf("policy shows %d files, %d bytes, %v", p.Moved, p.MovedBytes, err)
	}
	// Nothing is left to do, and a new file waits for its own idle time although its mtime is old.
	f.put(t, "b.txt", "two", 10)
	jobs := f.count(t, `SELECT COUNT(*) FROM slm_jobs`)
	f.pass(t)
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs`); n != jobs || !f.onSource("b.txt") {
		t.Fatalf("%d new jobs", n-jobs)
	}
}

func TestTierCopyKeepsSourceTree(t *testing.T) {
	f := newTier(t, nil)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs/nested"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/nested/a.txt", "nested", 10)
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT c.object_key FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE t.storage_id=? AND t.path='docs/nested/a.txt'`, f.source).Scan(&key); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("storage-%d/docs/nested/a.txt", f.source)
	if key != want {
		t.Fatalf("tier key = %q, want %q", key, want)
	}
}

func TestMigrateFlatTierCopiesToSourceTree(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	var generation int64
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT c.generation_id,c.object_key FROM slm_copies c WHERE c.role='tier' AND c.storage_id=?`, f.destA).Scan(&generation, &key); err != nil {
		t.Fatal(err)
	}
	legacy := fmt.Sprintf("slm-tier-%d-a.txt", generation)
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Rename(f.ctx, key, legacy); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE slm_copies SET object_key=? WHERE generation_id=? AND storage_id=?`, legacy, generation, f.destA)
	f.exec(t, `UPDATE slm_jobs SET object_key=? WHERE generation_id=? AND destination_id=? AND action='tier'`, legacy, generation, f.destA)
	newBody := []byte("new generation")
	newHash := sha256.Sum256(newBody)
	var newer int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO slm_generations(size,sha256,created_at,state,source_storage_id,source_path,source_etag)
		VALUES(?,?,?,'ready',?,'a.txt','new-etag') RETURNING id`, len(newBody), fmt.Sprintf("%x", newHash), 11, f.source).Scan(&newer); err != nil {
		t.Fatal(err)
	}
	newLegacy := fmt.Sprintf("slm-tier-%d-a.txt", newer)
	if _, err := b.Write(f.ctx, newLegacy, bytes.NewReader(newBody), int64(len(newBody)), time.Time{}); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO slm_jobs(dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id,destination_prefix)
		VALUES(?,?,'tier',?,?, 'done',0,?,?, '')`, fmt.Sprintf("legacy-tier-%d", newer), newer, f.destA, f.p.Revision, newLegacy, f.p.ID)
	f.exec(t, `INSERT INTO slm_copies(generation_id,storage_id,object_key,object_version,role,state,verified_at,method,checked_at)
		VALUES(?,?,?,'','tier','verified',1,'test',1)`, newer, f.destA, newLegacy)
	if n, err := MigrateTierLayout(f.ctx, f.d, f.fs, false); err != nil || n != 2 {
		t.Fatalf("dry run = %d, %v", n, err)
	}
	if _, err := b.Stat(f.ctx, legacy); err != nil {
		t.Fatalf("dry run moved object: %v", err)
	}
	f.exec(t, `UPDATE slm_jobs SET state='running' WHERE generation_id=? AND action='tier'`, generation)
	if _, err := MigrateTierLayout(f.ctx, f.d, f.fs, true); err == nil {
		t.Fatal("migration accepted a running tier job")
	}
	f.exec(t, `UPDATE slm_jobs SET state='done' WHERE generation_id=? AND action='tier'`, generation)
	if n, err := MigrateTierLayout(f.ctx, f.d, f.fs, true); err != nil || n != 2 {
		t.Fatalf("apply = %d, %v", n, err)
	}
	want := fmt.Sprintf("storage-%d/a.txt", f.source)
	oldVersion := fmt.Sprintf(".versions/%s/a.txt.%d", fmt.Sprintf("storage-%d", f.source), generation)
	for gen, wantKey := range map[int64]string{generation: oldVersion, newer: want} {
		if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE generation_id=? AND storage_id=?`, gen, f.destA).Scan(&key); err != nil || key != wantKey {
			t.Fatalf("migrated key = %q, want %q, err=%v", key, wantKey, err)
		}
		if _, err := b.Stat(f.ctx, wantKey); err != nil {
			t.Fatalf("migrated object %q missing: %v", wantKey, err)
		}
	}
	var event string
	if err := f.d.QueryRow(f.ctx, `SELECT payload FROM slm_manifest_events WHERE generation_id=? ORDER BY revision DESC LIMIT 1`, generation).Scan(&event); err != nil || !strings.Contains(event, oldVersion) {
		t.Fatalf("manifest event does not name migrated version %q: %v", oldVersion, err)
	}
	if r, err := b.Open(f.ctx, oldVersion); err != nil {
		t.Fatal(err)
	} else {
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(got) != "one" {
			t.Fatalf("saved version = %q, %v", got, err)
		}
	}
	if _, err := b.Stat(f.ctx, legacy); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy object remains: %v", err)
	}
	if n, err := MigrateTierLayout(f.ctx, f.d, f.fs, true); err != nil || n != 0 {
		t.Fatalf("repeat apply = %d, %v", n, err)
	}
}

func TestOrderedTierAdvancesOneLevelAndResetsIdleClock(t *testing.T) {
	f := newTier(t, nil)
	p := f.p
	p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, IdleDays: 1}, {StorageID: f.destB, Priority: 2, IdleDays: 2}}
	var err error
	if p, err = SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.p = p
	for _, name := range []string{"read.txt", "idle.txt"} {
		f.put(t, name, "content", 10)
	}
	f.pass(t)
	f.age(t, 24*60*60)
	f.pass(t)
	assertTierAt := func(name string, want int64) {
		t.Helper()
		var got int64
		if err := f.d.QueryRow(f.ctx, `SELECT c.storage_id FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE t.storage_id=? AND t.path=? AND t.released`, f.source, name).Scan(&got); err != nil || got != want {
			t.Fatalf("%s tier = %d, want %d: %v", name, got, want, err)
		}
	}
	assertTierAt("read.txt", f.destA)
	assertTierAt("idle.txt", f.destA)
	f.age(t, 24*60*60)
	f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 24*60*60)
	file, err := f.fs.Open(f.ctx, f.source, "read.txt")
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	f.pass(t)
	assertTierAt("read.txt", f.destA)
	assertTierAt("idle.txt", f.destA)
	f.age(t, 24*60*60)
	f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 24*60*60)
	f.pass(t)
	assertTierAt("idle.txt", f.destB)
	assertTierAt("read.txt", f.destA)
	f.age(t, 24*60*60)
	f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 24*60*60)
	f.pass(t)
	assertTierAt("read.txt", f.destB)
}

func TestOrderedTierTenDestinationsNeverSkipsLevels(t *testing.T) {
	f := newTier(t, nil)
	ids := []int64{f.destA, f.destB}
	for i := 2; i < 10; i++ {
		var id int64
		if err := f.d.InTx(f.ctx, func(tx *db.Tx) error {
			var err error
			id, err = f.fs.CreateLocal(f.ctx, tx, fmt.Sprintf("tier-%d", i))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.d.Exec(f.ctx, `UPDATE storages SET slm_only=TRUE WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	p := f.p
	p.Destinations = nil
	for i, id := range ids {
		p.Destinations = append(p.Destinations, Destination{StorageID: id, Priority: i + 1, IdleDays: 1})
	}
	var err error
	if p, err = SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	for level, id := range ids {
		f.age(t, 24*60*60)
		f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 24*60*60)
		f.pass(t)
		var got int64
		if err := f.d.QueryRow(f.ctx, `SELECT c.storage_id FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE t.storage_id=? AND t.path='a.txt' AND t.released`, f.source).Scan(&got); err != nil || got != id {
			t.Fatalf("level %d location %d, want %d: %v", level+1, got, id, err)
		}
	}
}

func TestTierDrainRestoresLastDestinationToSource(t *testing.T) {
	f := newTier(t, nil)
	f.p.SourceScope, f.p.StorageID = "storage", f.source
	var err error
	if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	if f.onSource("a.txt") {
		t.Fatal("file did not tier")
	}
	if _, err := StartTierDrain(f.ctx, f.d, f.p.ID, f.destA, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if !f.onSource("a.txt") || f.read(t, "a.txt") != "one" || f.count(t, `SELECT COUNT(*) FROM slm_tiered`) != 0 || f.count(t, `SELECT COUNT(*) FROM slm_copies WHERE role='tier'`) != 0 {
		t.Fatal("drain did not restore the source")
	}
	if f.count(t, `SELECT COUNT(*) FROM slm_policy_destinations WHERE policy_id=?`, f.p.ID) != 0 {
		t.Fatal("drained destination remains attached")
	}
}

func TestTierDrainKeepsSharedTierReferences(t *testing.T) {
	f := newTier(t, nil)
	f.p.SourceScope, f.p.StorageID = "storage", f.source
	var err error
	if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.age(t, tenDays)
	f.pass(t)
	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.fs.CopyTo(f.ctx, e, f.source, "shared.txt", false); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE copy_id=(SELECT copy_id FROM slm_tiered WHERE path='a.txt')`); n != 2 {
		t.Fatalf("shared tier references %d, want 2", n)
	}
	if _, err := StartTierDrain(f.ctx, f.d, f.p.ID, f.destA, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.read(t, "a.txt") != "one" || f.read(t, "shared.txt") != "one" {
		t.Fatal("drain lost a shared file reference")
	}
}

func TestTierDrainPreservesRetentionDeadlines(t *testing.T) {
	f := newTier(t, nil)
	f.p.SourceScope, f.p.StorageID = "storage", f.source
	f.p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, IdleDays: 1}, {StorageID: f.destB, Priority: 2, IdleDays: 1}}
	var err error
	if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
		t.Fatal(err)
	}
	f.put(t, "held.txt", "held", 11)
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.age(t, 24*60*60)
	f.pass(t)
	f.age(t, 24*60*60)
	f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 24*60*60)
	f.pass(t)
	deadline := time.Now().Unix() - 300
	f.exec(t, `UPDATE slm_copies SET deleted_at=? WHERE storage_id=? AND generation_id IN (SELECT id FROM slm_generations WHERE source_path='a.txt') AND role='tier'`, deadline, f.destB)
	f.exec(t, `UPDATE slm_copies SET deleted_at=0 WHERE storage_id=? AND generation_id IN (SELECT id FROM slm_generations WHERE source_path='held.txt') AND role='tier'`, f.destB)
	drain, err := StartTierDrain(f.ctx, f.d, f.p.ID, f.destB, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if drain.PolicyID != f.p.ID {
		t.Fatalf("drain policy ID %d, want %d", drain.PolicyID, f.p.ID)
	}
	for i := 0; i < 10; i++ {
		if err := f.w.tier(f.ctx); err != nil {
			t.Fatal(err)
		}
		drains, err := ListTierDrains(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		if drains[drain.PolicyID].State == "done" {
			break
		}
	}
	for name, want := range map[string]int64{"a.txt": deadline, "held.txt": 0} {
		var got int64
		if err := f.d.QueryRow(f.ctx, `SELECT c.deleted_at FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id WHERE c.storage_id=? AND c.role='tier' AND g.source_path=? ORDER BY c.id DESC LIMIT 1`, f.destA, name).Scan(&got); err != nil || got != want {
			t.Fatalf("%s retention deadline %d, want %d: %v", name, got, want, err)
		}
	}
}

func TestTierDrainPreviewAndStaleConfirmation(t *testing.T) {
	f := newTier(t, nil)
	f.p.SourceScope, f.p.StorageID = "storage", f.source
	var err error
	if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	preview, err := PreviewTierDrain(f.ctx, f.d, f.p.ID, f.destA, 0)
	if err != nil || preview.Objects != 1 || preview.Bytes != 3 || preview.PolicyRevision != f.p.Revision {
		t.Fatalf("preview %+v: %v", preview, err)
	}
	if _, err := StartTierDrainAtRevision(f.ctx, f.d, f.p.ID, f.destA, 0, preview.PolicyRevision+1); err == nil {
		t.Fatal("accepted stale preview revision")
	}
	if _, err := PreviewTierDrain(f.ctx, f.d, f.p.ID, f.destA, f.destB); err == nil {
		t.Fatal("accepted non-adjacent destination")
	}
}

func TestTierDrainMovesMiddleDestinationToNeighbor(t *testing.T) {
	f := newTier(t, nil)
	f.p.SourceScope, f.p.StorageID = "storage", f.source
	f.p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, IdleDays: 1}, {StorageID: f.destB, Priority: 2, IdleDays: 1}}
	var err error
	if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.age(t, 24*60*60)
	f.pass(t)
	f.age(t, 24*60*60)
	f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 24*60*60)
	f.pass(t)
	if _, err := StartTierDrain(f.ctx, f.d, f.p.ID, f.destB, f.destA); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	var got int64
	if err := f.d.QueryRow(f.ctx, `SELECT c.storage_id FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE t.storage_id=? AND t.path='a.txt'`, f.source).Scan(&got); err != nil || got != f.destA {
		t.Fatalf("placement %d, want %d: %v", got, f.destA, err)
	}
	if f.read(t, "a.txt") != "one" {
		t.Fatal("drained content changed")
	}
}

func TestTierDrainRetriesAfterDestinationFailureAndWorkerRestart(t *testing.T) {
	f := newTier(t, nil)
	f.p.SourceScope, f.p.StorageID = "storage", f.source
	f.p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, IdleDays: 1}, {StorageID: f.destB, Priority: 2, IdleDays: 14}}
	var err error
	if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	if f.onSource("a.txt") {
		t.Fatal("file did not tier to first destination")
	}
	drain, err := StartTierDrain(f.ctx, f.d, f.p.ID, f.destA, f.destB)
	if err != nil {
		t.Fatal(err)
	}
	f.fs.Close()
	dir := filepath.Join(f.fs.DataDir, "mirror-b")
	if err := os.Rename(dir, dir+".off"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err == nil {
		t.Fatal("drain passed with destination unavailable")
	}
	drains, err := ListTierDrains(f.ctx, f.d)
	if err != nil || drains[drain.PolicyID].State != "blocked" {
		t.Fatalf("drain state %+v: %v", drains[drain.PolicyID], err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".off", dir); err != nil {
		t.Fatal(err)
	}
	if err := f.fs.InvalidateBackend(f.destB); err != nil {
		t.Fatal(err)
	}
	if err := RetryTierDrain(f.ctx, f.d, drain.ID); err != nil {
		t.Fatal(err)
	}
	f.w = Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	for i := 0; i < 5; i++ {
		if err := f.w.tier(f.ctx); err != nil {
			t.Fatal(err)
		}
		drains, err = ListTierDrains(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		if drains[drain.PolicyID].State == "done" {
			break
		}
	}
	if drains[drain.PolicyID].State != "done" || f.read(t, "a.txt") != "one" {
		t.Fatalf("drain did not resume after restart: %+v", drains[drain.PolicyID])
	}
	var destination int64
	if err := f.d.QueryRow(f.ctx, `SELECT c.storage_id FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE t.storage_id=? AND t.path='a.txt'`, f.source).Scan(&destination); err != nil || destination != f.destB {
		t.Fatalf("drained placement %d, want %d: %v", destination, f.destB, err)
	}
}

func TestTierSourceMigrationKeepsStorageIDAndFutureWrites(t *testing.T) {
	f := newTier(t, nil)
	f.p.SourceScope, f.p.StorageID = "storage", f.source
	var err error
	if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.put(t, "a.txt", "new", 11)
	f.put(t, "tiered.txt", "tiered", 12)
	source, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Mkdir(f.ctx, ".ncc/trash"); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Write(f.ctx, ".ncc/trash/held.txt", strings.NewReader("retained"), 8, time.Unix(10, 0)); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	if f.onSource("a.txt") || f.read(t, "tiered.txt") != "tiered" {
		t.Fatal("pre-migration tier placement is invalid")
	}
	var fileID int64
	if err := f.d.QueryRow(f.ctx, `SELECT id FROM filecache WHERE storage_id=? AND path='a.txt'`, f.source).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	f.fs.Lock = func(context.Context, int64) (func(), error) { return func() {}, nil }
	migration, err := StartTierSourceMigration(f.ctx, f.d, f.p.ID, f.p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.w.progressTierSourceMigration(f.ctx); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := f.d.QueryRow(f.ctx, `SELECT config FROM storages WHERE id=?`, f.source).Scan(&before); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_source_migrations WHERE id=?`, migration.ID).Scan(&state); err != nil || state != "ready" {
		t.Fatalf("checkpoint state %q: %v", state, err)
	}
	var unchanged string
	if err := f.d.QueryRow(f.ctx, `SELECT config FROM storages WHERE id=?`, f.source).Scan(&unchanged); err != nil || unchanged != before {
		t.Fatalf("source config changed before cutover: %q %v", unchanged, err)
	}
	f.put(t, "concurrent.txt", "during migration", 12)
	if err := os.Rename(filepath.Join(f.fs.DataDir, "source"), filepath.Join(f.fs.DataDir, "source-offline")); err != nil {
		t.Fatal(err)
	}
	if err := f.fs.InvalidateBackend(f.source); err != nil {
		t.Fatal(err)
	}
	if err := f.w.progressTierSourceMigration(f.ctx); err == nil {
		t.Fatal("source outage did not block migration")
	}
	var lastError string
	if err := f.d.QueryRow(f.ctx, `SELECT state,last_error FROM slm_source_migrations WHERE id=?`, migration.ID).Scan(&state, &lastError); err != nil || state != "blocked" || lastError == "" {
		t.Fatalf("failed migration state %q %q: %v", state, lastError, err)
	}
	if err := os.Rename(filepath.Join(f.fs.DataDir, "source-offline"), filepath.Join(f.fs.DataDir, "source")); err != nil {
		t.Fatal(err)
	}
	if err := f.fs.InvalidateBackend(f.source); err != nil {
		t.Fatal(err)
	}
	if err := RetryTierSourceMigration(f.ctx, f.d, migration.ID); err != nil {
		t.Fatal(err)
	}
	// A new worker resumes the persisted ready checkpoint after a restart.
	f.w = Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := f.w.progressTierSourceMigration(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.w.progressTierSourceMigration(f.ctx); err != nil {
		t.Fatal(err)
	}
	var kind string
	var config string
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_source_migrations WHERE id=?`, migration.ID).Scan(&state); err != nil || state != "done" {
		t.Fatalf("migration state %q: %v", state, err)
	}
	if err := f.d.QueryRow(f.ctx, `SELECT kind,config FROM storages WHERE id=?`, f.source).Scan(&kind, &config); err != nil || kind != "local" || !strings.Contains(config, "source-migrations") {
		t.Fatalf("replacement config %q %q: %v", kind, config, err)
	}
	if got := f.read(t, "a.txt"); got != "new" {
		t.Fatalf("migrated read %q", got)
	}
	if got := f.read(t, "concurrent.txt"); got != "during migration" {
		t.Fatalf("concurrent write was lost: %q", got)
	}
	replacement, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	held, err := replacement.Open(f.ctx, ".ncc/trash/held.txt")
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(held)
	if closeErr := held.Close(); err == nil {
		err = closeErr
	}
	if err != nil || string(content) != "retained" {
		t.Fatalf("retained internal data %q: %v", content, err)
	}
	if got := f.read(t, "tiered.txt"); got != "tiered" {
		t.Fatalf("existing tier placement changed: %q", got)
	}
	versions, err := f.fs.Versions(f.ctx, fileID)
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions after migration: %d %v", len(versions), err)
	}
	if _, err := f.fs.RestoreVersion(f.ctx, fileID, versions[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, "a.txt"); got != "one" {
		t.Fatalf("restored version %q", got)
	}
	f.put(t, "later.txt", "future", 12)
	if got := f.read(t, "later.txt"); got != "future" {
		t.Fatalf("future write %q", got)
	}
	p, err := LoadPolicy(f.ctx, f.d, f.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.PathPrefix = "partial"
	p, err = SavePolicy(f.ctx, f.d, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StartTierSourceMigration(f.ctx, f.d, p.ID, p.Revision); err == nil {
		t.Fatal("accepted source migration for a filtered policy")
	}
}

// readySourceMigration has a migration of the whole source storage past its first pass.
func readySourceMigration(t *testing.T) (tierFixture, int64) {
	t.Helper()
	f := newTier(t, nil)
	f.p.SourceScope, f.p.StorageID = "storage", f.source
	var err error
	if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
		t.Fatal(err)
	}
	f.fs.Lock = func(context.Context, int64) (func(), error) { return func() {}, nil }
	m, err := StartTierSourceMigration(f.ctx, f.d, f.p.ID, f.p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.w.progressTierSourceMigration(f.ctx); err != nil {
		t.Fatal(err)
	}
	return f, m.ID
}

func (f tierFixture) finishSourceMigration(t *testing.T, id int64, objects int) {
	t.Helper()
	if err := f.w.progressTierSourceMigration(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_source_migrations WHERE id=? AND state='done' AND copied_objects=?`, id, objects); n != 1 {
		var state string
		var n int
		f.d.QueryRow(f.ctx, `SELECT state,copied_objects FROM slm_source_migrations WHERE id=?`, id).Scan(&state, &n)
		t.Fatalf("migration is %s with %d objects, want %d", state, n, objects)
	}
}

// The locked pass does not read a file again that the pass before the lock verified.
func TestSourceMigrationLockedPassSkipsUnchangedFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open a file without read permission")
	}
	f, id := readySourceMigration(t)
	old := filepath.Join(f.fs.DataDir, "source", "a.txt")
	f.fs.Lock = func(context.Context, int64) (func(), error) {
		// From here on, opening the source file fails.
		return func() {}, os.Chmod(old, 0)
	}
	t.Cleanup(func() { os.Chmod(old, 0o640) })
	f.finishSourceMigration(t, id, 1)
	if got := f.read(t, "a.txt"); got != "one" {
		t.Fatalf("migrated read %q", got)
	}
}

// What is saved, deleted or added between the pass before the lock and the lock reaches the new storage.
func TestSourceMigrationLockedPassCopiesChanges(t *testing.T) {
	f, id := readySourceMigration(t)
	f.put(t, "gone.txt", "gone", 10)
	f.fs.Lock = func(context.Context, int64) (func(), error) {
		f.put(t, "a.txt", "two", 10) // same size and date: only the ETag tells
		f.put(t, "added.txt", "added", 10)
		b, err := f.fs.Backend(f.ctx, f.source)
		if err != nil {
			return nil, err
		}
		return func() {}, b.Remove(f.ctx, "gone.txt")
	}
	f.finishSourceMigration(t, id, 3) // a.txt, added.txt and the version the save left
	if got := f.read(t, "a.txt"); got != "two" {
		t.Fatalf("saved file reads %q", got)
	}
	if got := f.read(t, "added.txt"); got != "added" {
		t.Fatalf("added file reads %q", got)
	}
	b, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(f.ctx, "gone.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleted file is on the new storage: %v", err)
	}
}

func TestStressOrderedTierThousandFiles(t *testing.T) {
	stressSkip(t)
	f := newTier(t, nil)
	p := f.p
	p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, IdleDays: 1}, {StorageID: f.destB, Priority: 2, IdleDays: 2}}
	p.PathPrefix = "stress"
	var err error
	if p, err = SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	const total = 1000
	if _, err := f.fs.Mkdir(f.ctx, f.source, "stress"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < total; i++ {
		f.put(t, fmt.Sprintf("stress/%04d.bin", i), "payload", 10)
	}
	f.pass(t)
	f.age(t, 24*60*60)
	f.pass(t)
	if n := f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE released AND copy_id IN (SELECT id FROM slm_copies WHERE storage_id=?)`, f.destA); n != total {
		t.Fatalf("first tier count %d, want %d", n, total)
	}
	f.age(t, 2*24*60*60)
	f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 2*24*60*60)
	f.pass(t)
	if n := f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE released AND copy_id IN (SELECT id FROM slm_copies WHERE storage_id=?)`, f.destB); n != total {
		t.Fatalf("second tier count %d, want %d", n, total)
	}
}

func TestStressOrderedTier100000Files(t *testing.T) {
	if os.Getenv("NCCLONE_TIER_STRESS_100K") != "1" {
		t.Skip("set NCCLONE_TIER_STRESS_100K=1 for the 100,000-file tier run")
	}
	storage.SetFsync(false)
	defer storage.SetFsync(true)
	f := newTier(t, nil)
	p := f.p
	p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, IdleDays: 1}, {StorageID: f.destB, Priority: 2, IdleDays: 1}}
	p.PathPrefix = "stress-100k"
	var err error
	if p, err = SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	const total = 100000
	if _, err := f.fs.Mkdir(f.ctx, f.source, p.PathPrefix); err != nil {
		t.Fatal(err)
	}
	be, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	var parent int64
	if err := f.d.QueryRow(f.ctx, `SELECT id FROM filecache WHERE storage_id=? AND path=?`, f.source, p.PathPrefix).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, total)
	const body = "payload"
	const workers = 8
	var writers sync.WaitGroup
	writeErrors := make(chan error, workers)
	for worker := 0; worker < workers; worker++ {
		writers.Add(1)
		go func(worker int) {
			defer writers.Done()
			for i := worker; i < total; i += workers {
				name := fmt.Sprintf("%06d.bin", i)
				paths[i] = p.PathPrefix + "/" + name
				if _, err := be.Write(f.ctx, paths[i], bytes.NewReader([]byte(body)), int64(len(body)), time.Unix(10, 0)); err != nil {
					writeErrors <- err
					return
				}
			}
		}(worker)
	}
	writers.Wait()
	close(writeErrors)
	for err := range writeErrors {
		t.Fatal(err)
	}
	for start := 0; start < total; start += 1000 {
		end := min(start+1000, total)
		values := make([]string, end-start)
		args := make([]any, 0, (end-start)*10)
		for i := start; i < end; i++ {
			name := fmt.Sprintf("%06d.bin", i)
			values[i-start] = "(?,?,?,?,?,?,?,?,?,?)"
			args = append(args, f.source, paths[i], parent, name, false, len(body), 10, 10, fmt.Sprintf("stress-%d", i), "")
		}
		q := `INSERT INTO filecache(storage_id,path,parent_id,name,is_dir,size,mtime,storage_mtime,etag,checksum) VALUES ` + strings.Join(values, ",")
		if _, err := f.d.Exec(f.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	pass := func() {
		t.Helper()
		if err := f.w.tier(f.ctx); err != nil {
			t.Fatal(err)
		}
		var copies sync.WaitGroup
		for worker := 0; worker < workers; worker++ {
			copies.Add(1)
			go func(worker int) {
				defer copies.Done()
				w := f.w
				w.drain(f.ctx, fmt.Sprintf("tier-stress-%d", worker))
			}(worker)
		}
		copies.Wait()
		if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE action='tier' AND state<>'done'`); n != 0 {
			t.Fatalf("%d tier jobs did not finish", n)
		}
		if err := f.w.tier(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	f.age(t, 24*60*60)
	pass()
	if n := f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE released AND copy_id IN (SELECT id FROM slm_copies WHERE storage_id=?)`, f.destA); n != total {
		t.Fatalf("first tier count %d, want %d", n, total)
	}
	f.age(t, 24*60*60)
	f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 24*60*60)
	pass()
	if n := f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE released AND copy_id IN (SELECT id FROM slm_copies WHERE storage_id=?)`, f.destB); n != total {
		t.Fatalf("second tier count %d, want %d", n, total)
	}
}

func TestTierLeavesFiles(t *testing.T) {
	for name, set := range map[string]func(*testing.T, tierFixture){
		"read": func(t *testing.T, f tierFixture) {
			file, err := f.fs.Open(f.ctx, f.source, "a.txt")
			if err != nil {
				t.Fatal(err)
			}
			file.Close()
		},
		"written": func(t *testing.T, f tierFixture) { f.put(t, "a.txt", "new", 10) },
		"pinned": func(t *testing.T, f tierFixture) {
			if err := Pin(f.ctx, f.d, f.source, 0, "a.txt"); err != nil {
				t.Fatal(err)
			}
		},
		"paused": func(t *testing.T, f tierFixture) {
			if err := SetPolicyEnabled(f.ctx, f.d, f.p.ID, false); err != nil {
				t.Fatal(err)
			}
		},
		"edited": func(t *testing.T, f tierFixture) {
			if _, err := SavePolicy(f.ctx, f.d, f.p); err != nil {
				t.Fatal(err)
			}
		},
		"deleted": func(t *testing.T, f tierFixture) {
			f.exec(t, `DELETE FROM slm_plans`)
			if err := DeletePolicy(f.ctx, f.d, f.p.ID); err != nil {
				t.Fatal(err)
			}
		},
	} {
		// The same must hold before the copy, between copy queue and run, and between copy and removal.
		for _, stage := range []string{"before", "queued", "copied"} {
			t.Run(name+" "+stage, func(t *testing.T) {
				f := newTier(t, nil)
				f.pass(t)
				f.age(t, tenDays)
				if stage != "before" {
					if err := f.w.tier(f.ctx); err != nil {
						t.Fatal(err)
					}
				}
				if stage == "copied" {
					f.copy(t)
					if f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE NOT released`) != 1 {
						t.Fatal("copy not recorded")
					}
				}
				set(t, f)
				f.pass(t)
				if !f.onSource("a.txt") {
					t.Fatal("source deleted")
				}
				if name == "deleted" {
					if err := PurgePolicy(f.ctx, f.d, f.p.ID); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestTierRenamedBetweenCopyAndRelease(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.copy(t)
	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.fs.Move(f.ctx, e, "b.txt", false); err != nil {
		t.Fatal(err)
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if !f.onSource("b.txt") {
		t.Fatal("the renamed file was removed on the basis of the old copy")
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE action = 'tier' AND state = 'pending'`); n != 1 {
		t.Fatalf("%d copies queued under the new name, want 1", n)
	}
	f.pass(t)
	if f.onSource("b.txt") || f.read(t, "b.txt") != "one" {
		t.Fatal("not moved under its new name")
	}
}

// TestFastSlowS3Live keeps a verified slow-disk mirror before moving the source to S3.
func TestFastSlowS3Live(t *testing.T) {
	f, prefix := newLiveTier(t)
	f.put(t, "a.txt", "three-level-content", 10)
	mirror, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: 5})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, mirror); err != nil {
		t.Fatal(err)
	}
	if f.verifiedCopies(t, f.destA) != 1 {
		t.Fatal("slow-disk mirror is not verified")
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "tier", DestinationID: f.destB, DestinationPrefix: prefix, GraceDays: 10, MinimumCopies: 2, TrashDays: 5})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	if f.onSource("a.txt") || f.read(t, "a.txt") != "three-level-content" {
		t.Fatal("fast source was not replaced by a readable S3 tier copy")
	}
}

func TestTierSourceMigrationS3Live(t *testing.T) {
	f, prefix := newLiveTier(t)
	f.put(t, "a.txt", "migrate-to-s3", 10)
	f.put(t, "empty.txt", "", 11)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "tier", SourceScope: "storage", StorageID: f.source, MinimumCopies: 1,
		Destinations: []Destination{{StorageID: f.destB, Prefix: prefix, Priority: 1, IdleDays: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.fs.Lock = func(context.Context, int64) (func(), error) { return func() {}, nil }
	m, err := StartTierSourceMigration(f.ctx, f.d, p.ID, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.w.progressTierSourceMigration(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.w.progressTierSourceMigration(f.ctx); err != nil {
		t.Fatal(err)
	}
	var state, kind string
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_source_migrations WHERE id=?`, m.ID).Scan(&state); err != nil || state != "done" {
		t.Fatalf("migration state %q: %v", state, err)
	}
	if err := f.d.QueryRow(f.ctx, `SELECT kind FROM storages WHERE id=?`, f.source).Scan(&kind); err != nil || kind != "s3" {
		t.Fatalf("source kind %q: %v", kind, err)
	}
	if f.read(t, "a.txt") != "migrate-to-s3" || f.read(t, "empty.txt") != "" {
		t.Fatal("migrated S3 data mismatch")
	}
	f.put(t, "later.txt", "future-write", 12)
	if f.read(t, "later.txt") != "future-write" {
		t.Fatal("future write missed replacement S3 storage")
	}
}

func newLiveTier(t *testing.T) (tierFixture, string) {
	t.Helper()
	config := os.Getenv("NCCLONE_TEST_S3")
	if config == "" {
		t.Skip("NCCLONE_TEST_S3 not set")
	}
	f := tierFixture{mirrorFixture: newMirrorFixture(t)}
	f.w = Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if _, err := f.d.Exec(f.ctx, `UPDATE storages SET kind = 's3', config = ? WHERE id = ?`, config, f.destB); err != nil {
		t.Fatal(err)
	}
	tier, err := f.fs.Backend(f.ctx, f.destB)
	if err != nil {
		t.Fatal(err)
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	prefix := fmt.Sprintf("ncclone-tier-test-%x", nonce)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := tier.Remove(ctx, prefix); err != nil {
			t.Errorf("remove S3 test prefix %q: %v", prefix, err)
		}
		if _, err := tier.Stat(ctx, prefix); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("S3 test prefix %q should be absent, stat error: %v", prefix, err)
		}
	})
	return f, prefix
}

func TestOrderedTierS3Live(t *testing.T) {
	f, prefix := newLiveTier(t)
	want := make(map[string][32]byte)
	for _, name := range []string{"read.txt", "idle.txt"} {
		body := strings.Repeat(name, 128)
		want[name] = sha256.Sum256([]byte(body))
		f.put(t, name, body, 10)
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{
		Action: "tier", SourceScope: "storage", StorageID: f.source, MinimumCopies: 1,
		Destinations: []Destination{
			{StorageID: f.destA, Priority: 1, IdleDays: 10},
			{StorageID: f.destB, Priority: 2, IdleDays: 30, Prefix: prefix},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	advance := func(days int64) {
		secs := days * 24 * 60 * 60
		f.age(t, secs)
		f.exec(t, `UPDATE slm_tiered SET entered_at = entered_at - ?`, secs)
		f.pass(t)
	}
	placement := func(name string, destination int64) {
		t.Helper()
		var got int64
		var key string
		if err := f.d.QueryRow(f.ctx, `SELECT c.storage_id, c.object_key FROM slm_tiered t
			JOIN slm_copies c ON c.id=t.copy_id WHERE t.storage_id=? AND t.path=? AND t.released`, f.source, name).Scan(&got, &key); err != nil {
			t.Fatal(err)
		}
		if got != destination || f.onSource(name) {
			t.Fatalf("%s placement = %d, want %d with no source bytes", name, got, destination)
		}
		if got == f.destB && !strings.HasPrefix(key, prefix+"/") {
			t.Fatalf("%s outside S3 test prefix: %q", name, key)
		}
		backend, err := f.fs.Backend(f.ctx, destination)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Stat(f.ctx, key); err != nil {
			t.Fatalf("%s missing from tier %d: %v", name, destination, err)
		}
	}
	checkRead := func(name string) {
		t.Helper()
		file, err := f.fs.Open(f.ctx, f.source, name)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		body, err := io.ReadAll(file)
		if err != nil {
			t.Fatal(err)
		}
		if sha256.Sum256(body) != want[name] {
			t.Fatalf("%s content changed", name)
		}
	}
	advance(10)
	placement("read.txt", f.destA)
	placement("idle.txt", f.destA)
	advance(15)
	checkRead("read.txt")
	advance(15)
	placement("read.txt", f.destA)
	placement("idle.txt", f.destB)
	advance(15)
	for name := range want {
		placement(name, f.destB)
		checkRead(name)
	}
	var s3Key string
	if err := f.d.QueryRow(f.ctx, `SELECT c.object_key FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE t.storage_id=? AND t.path='idle.txt'`, f.source).Scan(&s3Key); err != nil {
		t.Fatal(err)
	}
	drain := func(from, to int64) {
		t.Helper()
		d, err := StartTierDrain(f.ctx, f.d, p.ID, from, to)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 100; i++ {
			if err := f.w.tier(f.ctx); err != nil {
				t.Fatal(err)
			}
			states, err := ListTierDrains(f.ctx, f.d)
			if err != nil {
				t.Fatal(err)
			}
			if states[d.PolicyID].State == "done" {
				return
			}
			if states[d.PolicyID].State == "blocked" {
				t.Fatalf("drain blocked: %s", states[d.PolicyID].LastError)
			}
		}
		states, err := ListTierDrains(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		state := states[d.PolicyID]
		t.Fatalf("drain did not finish after 100 passes: state %q, moved %d/%d, error %q", state.State, state.MovedObjects, state.TotalObjects, state.LastError)
	}
	drain(f.destB, f.destA)
	b, err := f.fs.Backend(f.ctx, f.destB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(f.ctx, s3Key); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("drained S3 object still exists: %v", err)
	}
	drain(f.destA, 0)
	for name := range want {
		if !f.onSource(name) {
			t.Fatalf("%s did not return to source", name)
		}
		checkRead(name)
	}
}

func TestTierDestinationDown(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.fs.Close()
	dir := filepath.Join(f.fs.DataDir, "mirror-a")
	if err := os.Rename(dir, dir+".off"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.w.RunOnce(f.ctx, "tier-test"); err == nil {
		t.Fatal("copied to an unavailable storage")
	}
	if !f.onSource("a.txt") {
		t.Fatal("source deleted")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".off", dir); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE slm_jobs SET next_run = 0`)
	f.pass(t)
	if f.onSource("a.txt") || f.read(t, "a.txt") != "one" {
		t.Fatal("not moved after the storage came back")
	}
}

func TestTierDestinationCannotBeRemovedWhileInUse(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	p := f.p
	p.Destinations = []Destination{{StorageID: f.destB, Priority: 1, IdleDays: 14}}
	if _, err := SavePolicy(f.ctx, f.d, p); err == nil {
		t.Fatal("removed a tier destination with live data")
	}
}

func TestTierMinimumCopies(t *testing.T) {
	f := newTier(t, nil)
	f.exec(t, `UPDATE slm_policies SET minimum_copies = 2 WHERE id = ?`, f.p.ID)
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	if !f.onSource("a.txt") {
		t.Fatal("moved without a second copy")
	}
	m, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destB})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, m); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	if f.onSource("a.txt") {
		t.Fatal("not moved although a mirror holds a copy")
	}
	// The mirror copy serves the file while the tier copy is gone.
	if err := os.RemoveAll(filepath.Join(f.fs.DataDir, "mirror-a")); err != nil {
		t.Fatal(err)
	}
	file, err := f.fs.Open(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if b, err := io.ReadAll(file); err != nil || string(b) != "one" {
		t.Fatalf("read %q, %v", b, err)
	}
}

func TestTierSweepsUnusedObjects(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	objects := func() int { return f.count(t, `SELECT COUNT(*) FROM slm_copies WHERE role='tier'`) }
	f.put(t, "a.txt", "new", 10) // the old content is now a version
	f.pass(t)
	f.exec(t, `UPDATE slm_copies SET deleted_at = 1 WHERE deleted_at > 0`)
	f.pass(t)
	if objects() != 1 {
		t.Fatal("the object of a saved version was removed")
	}
	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	vs, err := f.fs.Versions(f.ctx, e.ID)
	if err != nil || len(vs) != 1 {
		t.Fatalf("versions %v, %v", vs, err)
	}
	if err := f.fs.DeleteVersion(f.ctx, e.ID, vs[0].ID); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	f.exec(t, `UPDATE slm_copies SET deleted_at = ? WHERE deleted_at > 0`, time.Now().Unix()-5*24*60*60+60)
	f.pass(t)
	if objects() != 1 {
		t.Fatal("removed before the keep days were over")
	}
	f.exec(t, `UPDATE slm_copies SET deleted_at = deleted_at - 60 WHERE deleted_at > 0`)
	f.pass(t)
	if objects() != 0 || f.count(t, `SELECT COUNT(*) FROM slm_copies WHERE role = 'tier'`) != 0 {
		t.Fatal("unused object kept")
	}
}

func TestTierCheckQuarantinesAndRecovers(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE role='tier' AND state='verified'`).Scan(&key); err != nil {
		t.Fatal(err)
	}
	object := filepath.Join(f.fs.DataDir, "mirror-a", filepath.FromSlash(key))
	check := func(body string) error {
		t.Helper()
		if err := os.WriteFile(object, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE slm_copies SET checked_at = 0`)
		if err := f.w.checkDue(f.ctx); err != nil {
			t.Fatal(err)
		}
		file, err := f.fs.Open(f.ctx, f.source, "a.txt")
		if err == nil {
			file.Close()
		}
		return err
	}
	if check("bad") == nil {
		t.Fatal("a damaged tier copy was served")
	}
	page, err := ListQuarantined(f.ctx, f.d, 0, 0)
	list := page.Rows
	if err != nil || len(list) != 1 || !list[0].Tier || !strings.Contains(list[0].Reason, "checksum") {
		t.Fatalf("quarantine list %+v, %v", list, err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE state = 'pending'`); n != 0 {
		t.Fatal("a repair from the missing source was queued")
	}
	if err := check("one"); err != nil {
		t.Fatalf("a restored tier copy is not served: %v", err)
	}
}

// A tier copy that failed must not make the mirror copy of the same content look out of date.
func TestAutoRecoverIgnoresTierGeneration(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	var gen int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO slm_generations(size,sha256,created_at,state,source_storage_id,source_path,source_etag,source_file_id)
		SELECT size,'',created_at,state,source_storage_id,source_path,source_etag,source_file_id FROM slm_generations WHERE source_path='docs/a.txt' RETURNING id`).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, `INSERT INTO slm_jobs(generation_id,action,dedupe_key,destination_id,policy_revision,state,next_run) VALUES (?,'tier','x',?,1,'failed',0)`, gen, f.destB); err != nil {
		t.Fatal(err)
	}
	if err := recoverMissing(f.ctx, Worker{Queue: Queue{DB: f.d}, Files: f.fs}, p); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.readSource(t, "docs/a.txt"); !ok || got != "hello" {
		t.Fatalf("restored file = %q (exists %v)", got, ok)
	}
}

// StartTierDrain starts a drain with no previewed revision to check against.
func StartTierDrain(ctx context.Context, d *db.DB, policyID, sourceID, targetID int64) (TierDrain, error) {
	return StartTierDrainAtRevision(ctx, d, policyID, sourceID, targetID, 0)
}

// orderedWithMirror mirrors a.txt to destA, the first tier, or to destB, the second, and sets two tiers of one day with
// minimum_copies 2. The file is cold afterwards.
func orderedWithMirror(t *testing.T, onSecond bool) tierFixture {
	t.Helper()
	f := newTier(t, nil)
	p := f.p
	p.MinimumCopies = 2
	p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, IdleDays: 1}, {StorageID: f.destB, Priority: 2, IdleDays: 1}}
	dst := f.destA
	if onSecond {
		dst = f.destB
	}
	m, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: dst})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, m); err != nil {
		t.Fatal(err)
	}
	if p, err = SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.p = p
	f.pass(t)
	f.age(t, 24*60*60)
	return f
}

// A mirror on the storage the file would move to is no second copy. Queueing the move anyway copied the file on every
// pass, as it was never released.
func TestOrderedTierDoesNotCopyOntoItsOnlyMirror(t *testing.T) {
	f := orderedWithMirror(t, false)
	for range 3 {
		// A job's key holds the second it was queued in: change the old keys instead of waiting.
		f.exec(t, `UPDATE slm_jobs SET dedupe_key = dedupe_key || ':old' WHERE action='tier'`)
		f.pass(t)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE action='tier'`); n != 0 || !f.onSource("a.txt") {
		t.Fatalf("%d tier copies, on source %v: want none and the file in place", n, f.onSource("a.txt"))
	}
}

// A mirror on destB lets the file move to destA, but not from there onto the mirror's storage.
func TestOrderedTierCountsMirrorPerStep(t *testing.T) {
	f := orderedWithMirror(t, true)
	tierOn := func(sid int64) int {
		return f.count(t, `SELECT COUNT(*) FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE t.released AND c.storage_id=?`, sid)
	}
	f.pass(t)
	if f.onSource("a.txt") || tierOn(f.destA) != 1 {
		t.Fatalf("a mirror beyond the next tier stopped the move: on source %v, on the first tier %d", f.onSource("a.txt"), tierOn(f.destA))
	}
	f.age(t, 2*24*60*60)
	f.exec(t, `UPDATE slm_tiered SET entered_at=entered_at-?`, 2*24*60*60)
	f.pass(t)
	if tierOn(f.destA) != 1 || tierOn(f.destB) != 0 {
		t.Fatalf("tier copies: %d on the first tier, %d beside the mirror; want 1 and 0", tierOn(f.destA), tierOn(f.destB))
	}
}
