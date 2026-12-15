package slm

import (
	"testing"

	"ncclone/internal/files"
)

func TestPolicyPreviewChoosesSpecificRuleAndRejectsStaleApproval(t *testing.T) {
	entries := []files.Entry{
		{ID: 1, StorageID: 2, Path: "photos/a.jpg", Size: 20},
		{ID: 2, StorageID: 2, Path: "photos/tmp.jpg", Size: 20},
	}
	policy := Policy{ID: 4, Revision: 9, StorageID: 2, PathPrefix: "photos", SizeGTE: 10, Action: "tier"}
	plan, err := BuildPlan(policy, entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Decisions) != 2 || plan.Decisions[0].Action != "tier" {
		t.Fatalf("plan = %+v", plan)
	}
	policy.Exclude = []string{"photos/tmp.jpg"}
	if err := plan.Approve(policy, entries); err == nil {
		t.Fatal("approved changed policy plan")
	}
	policy.Exclude = nil
	policy.Revision++
	if err := plan.Approve(policy, entries); err == nil {
		t.Fatal("approved stale policy revision")
	}
}

func TestPolicyPreviewBlocksEqualPriorityConflict(t *testing.T) {
	entry := files.Entry{ID: 1, StorageID: 2, Path: "a.bin", Size: 20}
	_, err := Evaluate([]files.Entry{entry}, []Policy{
		{Priority: 1, Glob: "*.bin", Action: "mirror"},
		{Priority: 1, Glob: "*.bin", Action: "tier"},
	})
	if err == nil {
		t.Fatal("accepted conflicting policies")
	}
}
