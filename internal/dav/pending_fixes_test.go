package dav

import (
	"net/http/httptest"
	"testing"
)

func TestIfNotTokenDoesNotHold(t *testing.T) {
	r := httptest.NewRequest("PUT", "/", nil)
	r.Header.Set("If", "(Not <opaquelocktoken:a>) (<opaquelocktoken:b>)")
	held := heldTokens(r)
	if held["opaquelocktoken:a"] || !held["opaquelocktoken:b"] {
		t.Fatalf("held = %v", held)
	}
}

func TestMTimeHeaderRejectsNaNAndHuge(t *testing.T) {
	for in, want := range map[string]int64{"1700000000.5": 1700000000, "NaN": 0, "1e30": 0, "-5": 0, "": 0} {
		r := httptest.NewRequest("PUT", "/", nil)
		r.Header.Set("X-OC-MTime", in)
		if got := mtimeHeader(r); got != want {
			t.Errorf("%q: got %d want %d", in, got, want)
		}
	}
}
