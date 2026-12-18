package web

import (
	"strings"
	"testing"
)

func TestBackgroundWorkShowsOnPerformanceTab(t *testing.T) {
	e := browserServer(t, "")
	e.web.rescan.set("Running")
	e.web.jobs.add(&job{ID: "t", Op: "copy", State: "running", Total: 2, userID: e.user.ID})
	d, err := e.web.perfStats(t.Context())
	if err != nil || !strings.Contains(d.Rescan, "starting") || len(d.Transfers) != 1 || d.Transfers[0].User != e.user.Username {
		t.Fatalf("%+v %v", d, err)
	}
}
