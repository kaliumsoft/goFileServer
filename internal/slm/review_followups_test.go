package slm

import (
	"errors"
	"testing"

	"ncclone/internal/files"
)

// followupMirror makes a mirror of the named source files and returns its policy with auto-recovery on.
func followupMirror(t *testing.T, names ...string) (mirrorFixture, Worker, Policy) {
	t.Helper()
	f := newMirrorFixture(t)
	for _, n := range names {
		f.put(t, n, "data-"+n, 10)
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: 30, AutoRecover: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	p, err = LoadPolicy(f.ctx, f.d, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return f, Worker{Queue: Queue{DB: f.d}, Files: f.fs}, p
}

func followupEntry(t *testing.T, f mirrorFixture, name string) *files.Entry {
	t.Helper()
	e, err := f.fs.Get(f.ctx, f.source, name)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// A file deleted in ncclone must not come back from the mirror, and neither must a file renamed before the follower ran.
func TestRecoveryLeavesDeletedAndMovedFilesAlone(t *testing.T) {
	f, w, p := followupMirror(t, "keep", "gone.txt", "moved.txt")
	var uid int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO users (username, display_name, home_storage_id, created_at) VALUES ('u','u',?,0) RETURNING id`, f.source).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fs.Trash(f.ctx, followupEntry(t, f, "gone.txt"), uid, "gone.txt"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.fs.MoveTo(f.ctx, followupEntry(t, f, "moved.txt"), f.source, "renamed.txt", false); err != nil {
		t.Fatal(err)
	}
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.readSource(t, "gone.txt"); ok {
		t.Error("deleted file came back")
	}
	if _, ok := f.readSource(t, "moved.txt"); ok {
		t.Error("renamed file came back under its old name")
	}
}

// A live mirror's job cannot be removed; a job that is not live can.
func TestLiveJobCannotBeRemoved(t *testing.T) {
	f, _, p := followupMirror(t, "keep")
	var job int64
	if err := f.d.QueryRow(f.ctx, `SELECT MAX(id) FROM slm_plans WHERE policy_id=?`, p.ID).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if err := DeletePlan(f.ctx, f.d, job); !errors.Is(err, ErrPlanLive) {
		t.Fatalf("live job removed: %v", err)
	}
	// An edit that is not run yet, even to another action, leaves the mirror running on that job.
	p.Action = "tier"
	for i := range p.Destinations {
		p.Destinations[i].IdleDays = 14
	}
	if _, err := SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	if err := DeletePlan(f.ctx, f.d, job); !errors.Is(err, ErrPlanLive) {
		t.Fatalf("live job removed after an edit: %v", err)
	}
	if err := DeletePlan(f.ctx, f.d, job+1000); err != nil {
		t.Fatalf("missing job: %v", err)
	}
}

// The last file of a storage, deleted in ncclone, still moves to the mirror trash.
func TestDeletingLastFileIsMirrored(t *testing.T) {
	f, w, _ := followupMirror(t, "only.txt")
	var uid int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO users (username, display_name, home_storage_id, created_at) VALUES ('u','u',?,0) RETURNING id`, f.source).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fs.Trash(f.ctx, followupEntry(t, f, "only.txt"), uid, "only.txt"); err != nil {
		t.Fatal(err)
	}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, f.ctx, w)
	var marked int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_copies WHERE deleted_at>0`).Scan(&marked); err != nil || marked != 1 {
		t.Fatalf("copies marked deleted = %d, %v", marked, err)
	}
}

// An edit that is not run yet leaves the live mirror's source watched.
func TestWatchKeepsLiveSourceAfterUnrunEdit(t *testing.T) {
	f, w, p := followupMirror(t, "keep")
	if _, err := f.d.Exec(f.ctx, "INSERT INTO mounts (storage_id, mount_point) VALUES (?, ?)", f.source, "src"); err != nil {
		t.Fatal(err)
	}
	p.SourceScope, p.StorageID = "storage", f.destB
	if _, err := SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	roots, err := w.localSources(f.ctx)
	if err != nil || len(roots) != 1 {
		t.Fatalf("watched after unrun edit: %v %v", roots, err)
	}
}

// The last folder of a storage, deleted in ncclone, takes the copies of the files inside to the mirror trash.
func TestDeletingLastFolderIsMirrored(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "dir"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "dir/a.txt", "aaa", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var uid int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO users (username, display_name, home_storage_id, created_at) VALUES ('u','u',?,0) RETURNING id`, f.source).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fs.Trash(f.ctx, followupEntry(t, f, "dir"), uid, "dir"); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := w.followSources(f.ctx); err != nil {
		t.Fatal(err)
	}
	drainJobs(t, f.ctx, w)
	var marked int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_copies WHERE deleted_at>0`).Scan(&marked); err != nil || marked != 1 {
		t.Fatalf("copies marked deleted = %d, %v", marked, err)
	}
}

// Pausing must not let the job an edited mirror resumes with be removed.
func TestPausedMirrorJobCannotBeRemoved(t *testing.T) {
	f, _, p := followupMirror(t, "keep")
	var job int64
	if err := f.d.QueryRow(f.ctx, `SELECT MAX(id) FROM slm_plans WHERE policy_id=?`, p.ID).Scan(&job); err != nil {
		t.Fatal(err)
	}
	p.TrashDays = 7
	if _, err := SavePolicy(f.ctx, f.d, p); err != nil {
		t.Fatal(err)
	}
	if err := SetPolicyEnabled(f.ctx, f.d, p.ID, false); err != nil {
		t.Fatal(err)
	}
	if live, err := liveMirrors(f.ctx, f.d); err != nil || len(live) != 0 {
		t.Fatalf("paused mirror is live: %+v %v", live, err)
	}
	removed := DeletePlan(f.ctx, f.d, job)
	if err := SetPolicyEnabled(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	if live, err := liveMirrors(f.ctx, f.d); err != nil || len(live) != 1 {
		t.Fatalf("mirror no longer runs after resume: %+v %v", live, err)
	}
	if !errors.Is(removed, ErrPlanLive) {
		t.Fatalf("job of a paused mirror removed: %v", removed)
	}
}
