package slm

import (
	"context"
	"fmt"

	"ncclone/internal/db"
)

// Status is what Admin > Storage lifecycle says about a policy or one of its jobs.
type Status struct {
	Text, Badge string
	Active      bool // job: copies are being made, so the page reloads its progress
	Mirror      bool // policy: it is a mirror, or still runs as one after an edit
	EditPending bool // policy: a mirror runs, or resumes, with older settings than the saved ones
}

// PolicyStatuses returns the status of each policy by its id.
func PolicyStatuses(ctx context.Context, d *db.DB, policies []Policy) (map[int64]Status, error) {
	jobs, err := mirrorJobs(ctx, d)
	if err != nil {
		return nil, err
	}
	mirrors := map[int64]Policy{}
	for _, m := range jobs {
		mirrors[m.ID] = m
	}
	statuses := make(map[int64]Status, len(policies))
	for _, p := range policies {
		m, runs := mirrors[p.ID]
		statuses[p.ID] = policyStatus(p, runs, runs && m.Revision != p.Revision)
	}
	return statuses, nil
}

// policyStatus: runs says a mirror runs (or resumes) from a job, old that it does so with older settings.
func policyStatus(p Policy, runs, old bool) Status {
	s := Status{Mirror: p.Action == "mirror" || runs, EditPending: old}
	switch {
	case p.Deleted:
		s.Text, s.Badge = "Deleted", "off"
	case p.Deleting:
		s.Text, s.Badge = "Deleting", "badge-pending"
	case !p.Enabled && old:
		s.Text, s.Badge = "Paused · edit not applied", "off"
	case !p.Enabled:
		s.Text, s.Badge = "Paused", "off"
	case old:
		s.Text, s.Badge = "Mirroring old settings", "badge-pending"
	case p.Action == "tier" && p.ApprovedRevision == p.Revision:
		s.Text, s.Badge = "Moving idle files", "badge-approved"
	case p.Action == "tier" && p.ApprovedRevision != 0:
		// Unlike a mirror, an edited tier policy stops until a new job is run.
		s.Text, s.Badge = "Stopped · edit not applied", "badge-pending"
	case p.Action != "mirror" && p.Action != "tier":
		s.Text, s.Badge = "No effect", "off"
	case p.Action == "mirror" && p.ApprovedRevision == p.Revision:
		s.Text, s.Badge = "Mirroring", "badge-approved"
	default:
		s.Text, s.Badge = "Not started", "badge-pending"
	}
	return s
}

type jobState struct {
	run, obsolete bool
	inUse         bool // the mirror runs, or resumes, on this job
	paused        bool // the policy is paused (not being deleted)
	tier          bool // the policy is a tier policy
	latest        bool // no job of the policy was run after this one
	deleting      bool // the policy is deleted or being deleted
	edited        bool // the policy was saved since the job was created
	left, failed  int  // copies queued or running, and failed
}

func jobStatus(j jobState) Status {
	active := j.left > 0 && !j.paused
	switch {
	case !j.run && j.obsolete:
		return Status{Text: "Replaced", Badge: "muted-badge"}
	case !j.run:
		return Status{Text: "Not run", Badge: "badge-pending"}
	case j.inUse && j.left > 0:
		s := Status{Text: "Initial copy running", Badge: "badge-approved", Active: active}
		if j.paused {
			s.Text, s.Badge = "Initial copy paused", "off"
		}
		if j.edited {
			s.Text += " · old settings"
			if !j.paused {
				s.Badge = "badge-pending"
			}
		}
		return s
	case j.inUse:
		s := Status{Text: "Initial copy done", Badge: "badge-approved"}
		if j.failed > 0 {
			s.Text, s.Badge = fmt.Sprintf("%s, %d failed", s.Text, j.failed), "badge-pending"
		}
		switch {
		case j.paused:
			s.Text, s.Badge = s.Text+" · mirroring paused", "off"
		case j.edited:
			s.Text, s.Badge = s.Text+" · mirroring with old settings", "badge-pending"
		default:
			s.Text += " · mirroring new files"
		}
		return s
	// A tier policy keeps moving files after the copies of its job are done, so it is never "Finished".
	case j.tier && j.latest:
		switch {
		case j.deleting:
			return Status{Text: "Stopped", Badge: "off"}
		case j.paused:
			return Status{Text: "Paused", Badge: "off"}
		case j.edited:
			return Status{Text: "Stopped · policy was edited", Badge: "badge-pending"}
		}
		return Status{Text: "Moving idle files", Badge: "badge-approved", Active: active}
	case j.obsolete && j.left > 0:
		if j.paused {
			return Status{Text: "Replaced · Paused", Badge: "off"}
		}
		return Status{Text: "Replaced · Running", Badge: "off", Active: active}
	case j.obsolete:
		return Status{Text: "Replaced", Badge: "muted-badge"}
	case j.left > 0 && j.paused:
		return Status{Text: "Paused", Badge: "off"}
	case j.left > 0:
		return Status{Text: "Running", Badge: "badge-approved", Active: active}
	case j.failed > 0:
		return Status{Text: "Finished with failures", Badge: "badge-pending"}
	default:
		return Status{Text: "Finished", Badge: "badge-approved"}
	}
}
