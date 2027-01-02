package slm

import (
	"iter"
	"testing"

	"kaliumstorage/internal/files"
)

func TestPolicyPreviewChoosesSpecificRuleAndRejectsStaleApproval(t *testing.T) {
	entries := []files.Entry{
		{ID: 1, StorageID: 2, Path: "photos/a.jpg", Size: 20},
		{ID: 2, StorageID: 2, Path: "photos/tmp.jpg", Size: 20},
	}
	policy := Policy{ID: 4, Revision: 9, StorageID: 2, PathPrefix: "photos", SizeGTE: 10, Action: "tier"}
	plan, err := BuildPlan(policy, seq(entries...))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Decisions) != 2 || plan.Decisions[0].Action != "tier" {
		t.Fatalf("plan = %+v", plan)
	}
	policy.Exclude = []string{"photos/tmp.jpg"}
	if err := plan.Approve(policy, seq(entries...)); err == nil {
		t.Fatal("approved changed policy plan")
	}
	policy.Exclude = nil
	policy.Revision++
	if err := plan.Approve(policy, seq(entries...)); err == nil {
		t.Fatal("approved stale policy revision")
	}
}

func TestPolicyPreviewBlocksEqualPriorityConflict(t *testing.T) {
	entry := files.Entry{ID: 1, StorageID: 2, Path: "a.bin", Size: 20}
	_, err := Evaluate(seq(entry), []Policy{
		{Priority: 1, Glob: "*.bin", Action: "mirror"},
		{Priority: 1, Glob: "*.bin", Action: "tier"},
	})
	if err == nil {
		t.Fatal("accepted conflicting policies")
	}
}

func TestPolicyPreviewEvaluatesNestedAllAnySelectors(t *testing.T) {
	entries := []files.Entry{
		{ID: 1, Path: "photos/a.jpg", Size: 20},
		{ID: 2, Path: "photos/a.txt", Size: 20},
		{ID: 3, Path: "photos/b.jpg", Size: 5},
	}
	policy := Policy{Action: "tier", Selector: Selector{All: []Selector{
		{SizeGTE: 10},
		{Any: []Selector{{Glob: "*.jpg"}, {Glob: "*.png"}}},
	}}}
	decisions, err := Evaluate(seq(entries...), []Policy{policy})
	if err != nil || len(decisions) != 1 || decisions[0].EntryID != 1 {
		t.Fatalf("decisions = %+v, err = %v", decisions, err)
	}
}

// seq is a hand-made file list, as PolicyEntries would give it.
func seq(entries ...files.Entry) iter.Seq2[files.Entry, error] {
	return func(yield func(files.Entry, error) bool) {
		for _, e := range entries {
			if !yield(e, nil) {
				return
			}
		}
	}
}
