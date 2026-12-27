package slm

import (
	"fmt"
	"testing"
)

func TestJobStatus(t *testing.T) {
	for _, c := range []struct {
		in     jobState
		text   string
		badge  string
		active bool
	}{
		{jobState{}, "Not run", "badge-pending", false},
		{jobState{obsolete: true}, "Replaced", "muted-badge", false},
		{jobState{run: true, inUse: true, left: 2}, "Initial copy running", "badge-approved", true},
		{jobState{run: true, inUse: true, left: 2, edited: true, obsolete: true}, "Initial copy running · old settings", "badge-pending", true},
		{jobState{run: true, inUse: true, left: 2, paused: true}, "Initial copy paused", "off", false},
		{jobState{run: true, inUse: true, left: 2, paused: true, edited: true}, "Initial copy paused · old settings", "off", false},
		{jobState{run: true, inUse: true}, "Initial copy done · mirroring new files", "badge-approved", false},
		// A newer job that was not run yet makes this one obsolete, but the mirror still runs on it.
		{jobState{run: true, inUse: true, obsolete: true}, "Initial copy done · mirroring new files", "badge-approved", false},
		{jobState{run: true, inUse: true, failed: 3}, "Initial copy done, 3 failed · mirroring new files", "badge-pending", false},
		{jobState{run: true, inUse: true, edited: true}, "Initial copy done · mirroring with old settings", "badge-pending", false},
		{jobState{run: true, inUse: true, paused: true}, "Initial copy done · mirroring paused", "off", false},
		{jobState{run: true, inUse: true, paused: true, edited: true, failed: 1}, "Initial copy done, 1 failed · mirroring paused", "off", false},
		{jobState{run: true, obsolete: true}, "Replaced", "muted-badge", false},
		{jobState{run: true, obsolete: true, failed: 1}, "Replaced", "muted-badge", false},
		{jobState{run: true, obsolete: true, left: 1}, "Replaced · Running", "off", true},
		{jobState{run: true, obsolete: true, left: 1, paused: true}, "Replaced · Paused", "off", false},
		{jobState{run: true, left: 1}, "Running", "badge-approved", true},
		{jobState{run: true, left: 1, paused: true}, "Paused", "off", false},
		{jobState{run: true}, "Finished", "badge-approved", false},
		{jobState{run: true, paused: true}, "Finished", "badge-approved", false},
		{jobState{run: true, failed: 1}, "Finished with failures", "badge-pending", false},
	} {
		if got := jobStatus(c.in); got != (Status{Text: c.text, Badge: c.badge, Active: c.active}) {
			t.Errorf("%+v: got %+v, want %q %q %v", c.in, got, c.text, c.badge, c.active)
		}
	}
}

func TestPolicyStatus(t *testing.T) {
	mirror := Policy{Action: "mirror", Enabled: true, Revision: 2, ApprovedRevision: 2}
	edited, unrun, paused, tier := mirror, mirror, mirror, Policy{Action: "tier", Enabled: true, Revision: 2, ApprovedRevision: 2}
	tierEdited, tierUnrun, tierPaused, retire := tier, tier, tier, mirror
	tierEdited.ApprovedRevision, tierUnrun.ApprovedRevision, tierPaused.Enabled, retire.Action = 1, 0, false, "retire"
	edited.ApprovedRevision, unrun.ApprovedRevision, paused.Enabled = 1, 0, false
	deleting, deleted := paused, paused
	deleting.Deleting, deleted.Deleting, deleted.Deleted = true, true, true
	for _, c := range []struct {
		p         Policy
		runs, old bool
		text      string
		badge     string
	}{
		{mirror, true, false, "Mirroring", "badge-approved"},
		{edited, true, true, "Mirroring old settings", "badge-pending"},
		{edited, false, false, "Not started", "badge-pending"},
		{unrun, false, false, "Not started", "badge-pending"},
		{paused, true, false, "Paused", "off"},
		{paused, true, true, "Paused · edit not applied", "off"},
		{paused, false, false, "Paused", "off"},
		{tier, false, false, "Moving idle files", "badge-approved"},
		{tierEdited, false, false, "Stopped · edit not applied", "badge-pending"},
		{tierUnrun, false, false, "Not started", "badge-pending"},
		{tierPaused, false, false, "Paused", "off"},
		{retire, false, false, "No effect", "off"},
		{deleting, false, false, "Deleting", "badge-pending"},
		{deleted, false, false, "Deleted", "off"},
	} {
		if got := policyStatus(c.p, c.runs, c.old); got.Text != c.text || got.Badge != c.badge {
			t.Errorf("%+v runs=%v old=%v: got %+v, want %q %q", c.p, c.runs, c.old, got, c.text, c.badge)
		}
	}
}

// A tier job follows its policy: it moves idle files long after its own copies are done.
func TestTierJobStatus(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "tier", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	var plan, generation int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO slm_plans (policy_id,policy_revision,scope_digest,summary,approved_at,decision_count)
		VALUES (?,?,'digest','[]',1,1) RETURNING id`, p.ID, p.Revision).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if err := f.d.QueryRow(f.ctx, `INSERT INTO slm_generations (size,sha256,created_at,state) VALUES (5,'',1,'ready') RETURNING id`).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, `INSERT INTO slm_jobs (dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id,destination_prefix)
		VALUES (?,?,'tier',?,?,'pending',0,'a',?,'')`, fmt.Sprintf("slm-plan-%d-1", plan), generation, f.destA, p.Revision, p.ID); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := f.d.Exec(f.ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	want := func(id int64, text, badge string, active bool) {
		t.Helper()
		plans, err := ListPlans(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		for _, pl := range plans {
			if pl.ID == id {
				if got := pl.Status; got.Text != text || got.Badge != badge || got.Active != active {
					t.Errorf("job %d: got %+v, want %q %q %v", id, got, text, badge, active)
				}
				return
			}
		}
		t.Fatalf("job %d missing", id)
	}
	exec(`UPDATE slm_policies SET approved_revision=revision`)
	want(plan, "Moving idle files", "badge-approved", true)
	exec(`UPDATE slm_jobs SET state='done'`)
	want(plan, "Moving idle files", "badge-approved", false)
	if err := SetPolicyEnabled(f.ctx, f.d, p.ID, false); err != nil {
		t.Fatal(err)
	}
	want(plan, "Paused", "off", false)
	if err := SetPolicyEnabled(f.ctx, f.d, p.ID, true); err != nil {
		t.Fatal(err)
	}
	// A newer job that was not run yet does not stop the one that was.
	var next int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO slm_plans (policy_id,policy_revision,scope_digest,summary,decision_count)
		VALUES (?,?,'next','[]',0) RETURNING id`, p.ID, p.Revision).Scan(&next); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE slm_plans SET obsolete_at=1 WHERE scope_digest='digest'`)
	want(plan, "Moving idle files", "badge-approved", false)
	want(next, "Not run", "badge-pending", false)
	exec(`UPDATE slm_policies SET revision=revision+1`)
	want(plan, "Stopped · policy was edited", "badge-pending", false)
	want(next, "Replaced", "muted-badge", false)
	exec(`UPDATE slm_plans SET approved_at=2 WHERE scope_digest='next'`)
	want(plan, "Replaced", "muted-badge", false)
	exec(`UPDATE slm_policies SET enabled=FALSE, deleting=TRUE, approved_revision=NULL`)
	want(next, "Stopped", "off", false)
}
