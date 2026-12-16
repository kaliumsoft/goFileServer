package slm

import (
	"errors"
	"testing"
)

func TestDeleteMissingPolicyReportsNotFound(t *testing.T) {
	f := newMirrorFixture(t)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := DeletePolicy(f.ctx, f.d, p.ID); err != nil {
		t.Fatal(err)
	}
	// A second delete (double submit, stale page) must say "not found", not a raw SQL error.
	if err := DeletePolicy(f.ctx, f.d, p.ID); !errors.Is(err, ErrPolicyNotFound) {
		t.Fatalf("second delete err = %v, want ErrPolicyNotFound", err)
	}
}
