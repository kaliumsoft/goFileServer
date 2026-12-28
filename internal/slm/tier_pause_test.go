//go:build unix

package slm

import (
	"errors"
	"io/fs"
	"testing"

	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// queuedTier has a.txt idle long enough to move, with its copy queued and not started.
func queuedTier(t *testing.T) tierFixture {
	t.Helper()
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE action='tier' AND state='pending'`); n != 1 {
		t.Fatalf("%d copies are queued, want 1", n)
	}
	return f
}

func (f tierFixture) setEnabled(t *testing.T, enabled bool) {
	t.Helper()
	if err := SetPolicyEnabled(f.ctx, f.d, f.p.ID, enabled); err != nil {
		t.Fatal(err)
	}
}

// moved fails unless a.txt left the source and is still readable.
func (f tierFixture) moved(t *testing.T) {
	t.Helper()
	if f.onSource("a.txt") || f.read(t, "a.txt") != "one" {
		t.Fatal("a.txt was not moved")
	}
}

func TestTierPauseStopsQueuedCopies(t *testing.T) {
	f := queuedTier(t)
	f.setEnabled(t, false)
	if job, err := f.w.Queue.Claim(f.ctx, "paused", f.w.lease()); err != nil || job != nil {
		t.Fatalf("claimed while paused: %+v %v", job, err)
	}
	f.pass(t)
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE state='failed' AND last_error=?`, TierStoppedMessage); n != 1 || !f.onSource("a.txt") {
		t.Fatalf("%d jobs ended by the pause", n)
	}
	f.setEnabled(t, true)
	// The key of a queued copy holds the second it was queued in.
	f.exec(t, `UPDATE slm_jobs SET dedupe_key=dedupe_key || ':old'`)
	f.pass(t)
	f.moved(t)
}

// A worker that stopped leaves its job running. The pass ends it too, or it would hold the file back for good.
func TestTierPauseEndsExpiredRunningJob(t *testing.T) {
	f := queuedTier(t)
	f.exec(t, `UPDATE slm_jobs SET state='running', lease_owner='gone', lease_until=1 WHERE action='tier'`)
	f.setEnabled(t, false)
	f.pass(t)
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE state='failed' AND last_error=?`, TierStoppedMessage); n != 1 {
		t.Fatalf("%d jobs ended by the pause", n)
	}
}

// A job claimed just before the pause is put back without being started.
func TestTierPauseAfterClaim(t *testing.T) {
	f := queuedTier(t)
	batch := f.w.newCopyBatch(f.ctx)
	f.w.claims = &claimCache{}
	h, err := f.w.next(f.ctx, "claimed", batch)
	if err != nil || h == nil {
		t.Fatal(h, err)
	}
	f.setEnabled(t, false)
	if err := f.w.run(f.ctx, h, batch); err != nil || len(batch.items) != 0 {
		t.Fatalf("copy started: %d %v", len(batch.items), err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE action='tier' AND state='pending' AND lease_owner=''`); n != 1 {
		t.Fatalf("%d jobs are queued, want 1", n)
	}
}

// A copy that is written when the pause comes is refused at its commit, and its object is removed.
func TestTierPauseDuringUpload(t *testing.T) {
	f := queuedTier(t)
	before := f.view(t, "a.txt")
	batch := f.w.newCopyBatch(f.ctx)
	f.w.claims = &claimCache{}
	h, err := f.w.next(f.ctx, "uploading", batch)
	if err != nil || h == nil {
		t.Fatal(h, err)
	}
	if err := f.w.run(f.ctx, h, batch); err != nil || len(batch.items) != 1 {
		t.Fatalf("copy not written: %d %v", len(batch.items), err)
	}
	f.setEnabled(t, false)
	if err := f.w.commitBatch(f.ctx, batch); err != nil {
		t.Fatal(err)
	}
	if !f.onSource("a.txt") || f.read(t, "a.txt") != "one" || f.view(t, "a.txt") != before {
		t.Fatal("the source changed")
	}
	f.emptied(t)
	// The source did not change, so the job must not say it was superseded.
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE state='failed' AND last_error=?`, TierStoppedMessage); n != 1 {
		t.Fatalf("%d jobs ended as stopped", n)
	}
	f.setEnabled(t, true)
	f.exec(t, `UPDATE slm_jobs SET dedupe_key=dedupe_key || ':old'`)
	f.pass(t)
	f.moved(t)
}

// A pause during the final move must not leave the object at its final name.
func TestTierPauseDuringPublish(t *testing.T) {
	f := queuedTier(t)
	s := &slowStore{u: &uploads{writes: map[string]int{}}}
	final := ""
	s.copied = func(to string) {
		if final == "" {
			final = to
			f.setEnabled(t, false)
		}
	}
	wrapBackend(t, f.mirrorFixture, f.p.DestinationID, func(b storage.Backend) storage.Backend {
		s.Backend = files.Raw(b)
		return exactStore{s}
	})
	f.w.drain(f.ctx, "publishing")
	if final == "" {
		t.Fatal("nothing was published")
	}
	if _, err := s.Backend.Stat(f.ctx, final); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the object stayed at", final, err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_jobs WHERE state='failed' AND last_error=?`, TierStoppedMessage); n != 1 || !f.onSource("a.txt") {
		t.Fatalf("%d jobs ended as stopped", n)
	}
}

func TestApproveRefusesPausedPolicy(t *testing.T) {
	for _, action := range []string{"mirror", "tier"} {
		t.Run(action, func(t *testing.T) {
			f := newMirrorFixture(t)
			p, err := SavePolicy(f.ctx, f.d, Policy{Action: action, DestinationID: f.destA})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := CreatePlan(f.ctx, f.d, p, seq())
			if err != nil {
				t.Fatal(err)
			}
			if err := SetPolicyEnabled(f.ctx, f.d, p.ID, false); err != nil {
				t.Fatal(err)
			}
			// p was loaded before the pause, as when a pause comes between loading and approving.
			if err := ApprovePlan(f.ctx, f.d, plan.ID, p, seq(), 1); !errors.Is(err, ErrPolicyPaused) {
				t.Fatalf("approve: %v", err)
			}
			var n int
			if err := f.d.QueryRow(f.ctx, `SELECT (SELECT COUNT(*) FROM slm_plans WHERE approved_at IS NOT NULL)
				+ (SELECT COUNT(*) FROM slm_policies WHERE approved_revision IS NOT NULL)`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("approved while paused: %d %v", n, err)
			}
		})
	}
}
