package slm

import "testing"

func TestPolicySummaryNamesRuleAndDestination(t *testing.T) {
	p := Policy{Action: "mirror", Enabled: true, SourceScope: "any", Glob: "*.jpg", DestinationID: 3, MinimumCopies: 2, Priority: 1, GraceDays: 14}
	want := "Mirror files named *.jpg from any storage to storage #3, 2 verified copies, priority 1, grace 14 days"
	if got := p.Summary(); got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	paused := Policy{Action: "retire", Enabled: false, SourceScope: "storage", StorageID: 5, PathPrefix: "old", MinimumCopies: 1, GraceDays: 30}
	if got := paused.Summary(); got != "Retire files under old from storage #5, 1 verified copies, priority 0, grace 30 days (paused)" {
		t.Fatalf("retire summary = %q", got)
	}
}
