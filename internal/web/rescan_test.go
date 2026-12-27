package web

import (
	"strings"
	"testing"
)

func TestBackgroundWorkShowsOnPerformanceTab(t *testing.T) {
	e := browserServer(t, "")
	e.web.rescan.set("Running")
	e.web.jobs.add(&job{ID: "t", Op: "copy", State: "running", Total: 2, userID: e.user.ID})
	// The reload script looks for this mark, not for the word.
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if body := e.request("GET", "/admin?tab=mounts", nil, true).Body.String(); !strings.Contains(body, "<span data-active>Running</span>") {
		t.Error("running rescan is not marked")
	}
	d, err := e.web.perfStats(t.Context())
	if err != nil || !strings.Contains(d.Rescan, "starting") || len(d.Transfers) != 1 || d.Transfers[0].User != e.user.Username {
		t.Fatalf("%+v %v", d, err)
	}
}
