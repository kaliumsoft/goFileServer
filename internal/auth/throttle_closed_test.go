package auth

import (
	"errors"
	"net/http/httptest"
	"testing"

	"kaliumstorage/internal/kv"
)

// With the counters unreadable, every throttle check refuses; a store outage must not switch guessing limits off.
func TestThrottleFailsClosedWhenStoreDown(t *testing.T) {
	a := &Auth{KV: kv.Broken(errors.New("store down"))}
	r := httptest.NewRequest("GET", "/", nil)
	if !a.Throttled(r, "alice") {
		t.Fatal("Throttled let a sign-in through with the store down")
	}
	if !a.LinkThrottled(r) {
		t.Fatal("LinkThrottled let a link guess through with the store down")
	}
	if a.FlowStartAllowed(r) {
		t.Fatal("FlowStartAllowed allowed a flow start with the store down")
	}
	if a.AllowRecipientSearch(r, 1) {
		t.Fatal("recipient search allowed with the store down")
	}
}
