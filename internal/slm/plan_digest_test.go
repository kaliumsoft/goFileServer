package slm

import "testing"

func TestPlanDigestFollowsPolicySettings(t *testing.T) {
	digest := func(p Policy) string {
		t.Helper()
		plan, err := BuildPlan(p, seq())
		if err != nil {
			t.Fatal(err)
		}
		return plan.ScopeDigest
	}
	p := Policy{ID: 1, Revision: 1, Action: "mirror", DestinationID: 2, TrashDays: 30, Destinations: []Destination{{StorageID: 2}}}
	running := p
	running.Revision, running.ApprovedRevision, running.Health = 2, 2, "healthy"
	running.Destinations = []Destination{{StorageID: 2, Health: "healthy"}}
	if digest(running) != digest(p) {
		t.Fatal("running state changed the digest")
	}
	changed := p
	changed.TrashDays = 0
	if digest(changed) == digest(p) {
		t.Fatal("a changed setting kept the digest")
	}
}
