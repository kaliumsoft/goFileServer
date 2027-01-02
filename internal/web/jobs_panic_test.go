package web

import (
	"context"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/vfs"
)

func TestTransferJobPanicFailsAndReleasesResources(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.web.FS.Mkdir(ctx, e.user, "dst"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.web.FS.Put(ctx, e.user, "source.txt", strings.NewReader("hello"), 5, 0, "", vfs.Conditions{}); err != nil {
		t.Fatal(err)
	}
	paths := []string{"source.txt"}
	res, err := e.web.FS.Reserve(ctx, e.user, "dst", paths, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if held := e.web.FS.Held(e.user); held != 5 {
		t.Fatalf("reservation held %d bytes, want 5", held)
	}
	base, cancel := context.WithCancel(res.With(ctx))
	defer cancel()
	j := &job{ID: "panic", Op: "copy", Dest: "dst", Total: 1, State: "running", userID: e.user.ID, cancel: cancel}
	e.web.jobs.add(j)
	escaped := make(chan any, 1)
	go func() {
		defer func() { escaped <- recover() }()
		// A nil service triggers an unexpected panic after the job acquires its slot.
		e.web.jobs.run(base, nil, e.user, j, paths, "", res)
	}()
	select {
	case p := <-escaped:
		if p != nil {
			t.Errorf("job panic escaped its goroutine boundary: %v", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("panicking job did not finish")
	}
	jobs := e.web.jobs.forUser(e.user.ID)
	if len(jobs) != 1 || jobs[0].State != "failed" || jobs[0].Error != "failed unexpectedly (see the server log)" || jobs[0].Current != "" || jobs[0].ended.IsZero() {
		t.Errorf("panic was not reported as a finished failure: %+v", jobs)
	}
	if held := e.web.FS.Held(e.user); held != 0 {
		t.Errorf("panicking job left %d bytes reserved", held)
	}
	if slots := len(e.web.jobs.sem); slots != 0 {
		t.Errorf("panicking job kept %d execution slots", slots)
	}
	if base.Err() != context.Canceled {
		t.Errorf("panicking job context was not cancelled: %v", base.Err())
	}
	res, err = e.web.FS.Reserve(ctx, e.user, "dst", paths, false, "")
	if err != nil {
		t.Fatal(err)
	}
	base, cancel = context.WithCancel(res.With(ctx))
	defer cancel()
	j = &job{ID: "next", Op: "copy", Dest: "dst", Total: 1, State: "running", userID: e.user.ID, cancel: cancel}
	e.web.jobs.add(j)
	go e.web.jobs.run(base, e.web.FS, e.user, j, paths, "", res)
	select {
	case <-base.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("next job did not finish")
	}
	jobs = e.web.jobs.forUser(e.user.ID)
	if len(jobs) != 2 || jobs[1].State != "done" || jobs[1].Done != 1 {
		t.Fatalf("next job failed after panic: %+v", jobs)
	}
	if _, err := e.web.FS.Stat(ctx, e.user, "dst/source.txt"); err != nil {
		t.Fatalf("next job did not copy the file: %v", err)
	}
}
