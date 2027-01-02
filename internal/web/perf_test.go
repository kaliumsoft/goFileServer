package web

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/slm"
)

func TestPerformanceTab(t *testing.T) {
	e := browserServer(t, "")
	if w := e.request("GET", "/admin/perf", nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", w.Code)
	}
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE users SET is_admin = TRUE`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO storages (id, kind, config) VALUES (91, 'local', '{}')`,
		`INSERT INTO slm_generations (id, size, sha256, created_at, state, source_path) VALUES (900, 3000, '', 1, 'ready', 'big.bin')`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, finished_at)
			VALUES ('d', 900, 'copy', 91, 1, 'done', 0, 'a', 9999999999)`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key)
			VALUES ('r', 900, 'copy', 91, 1, 'running', 0, 'b')`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, last_error)
			VALUES ('f', 900, 'copy', 91, 1, 'failed', 0, 'c', 'disk full')`,
	} {
		if _, err := e.files.DB.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	db.TakeLatency()
	if _, err := e.files.DB.Exec(t.Context(), `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	addPerfSample(perfSample{cpu: 50, mem: 1 << 20, db: db.TakeLatency(), span: perfEvery})
	for _, path := range []string{"/admin?tab=perf", "/admin/perf"} {
		body := e.request("GET", path, nil, true).Body.String()
		for _, want := range []string{"<strong>1</strong> running", "<strong>1</strong> failed", "big.bin", "disk full", "about <strong>", "<polyline", " ms</td>"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %s", path, want)
			}
		}
	}
}

func TestPerformanceTabSupersededJobsAreAWarning(t *testing.T) {
	e := browserServer(t, "")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.files.DB.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	page := func() string { return e.request("GET", "/admin/perf", nil, true).Body.String() }
	exec(`UPDATE users SET is_admin = TRUE`)
	exec(`INSERT INTO storages (id, kind, config) VALUES (91, 'local', '{}')`)
	exec(`INSERT INTO slm_generations (id, size, sha256, created_at, state, source_path) VALUES (900, 3000, '', 1, 'ready', 'big.bin')`)
	const insert = `INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, last_error, finished_at)
		VALUES (?, 900, 'copy', 91, 1, 'failed', 0, ?, ?, ?)`
	exec(insert, "real", "real", "disk full", 1)
	if body := page(); strings.Contains(body, "Warning:") {
		t.Errorf("warning without superseded jobs: %s", body)
	}
	for i := range 11 {
		key := "s" + strconv.Itoa(i)
		exec(insert, key, key, slm.SupersededMessage, 100+i)
	}
	body := page()
	for _, want := range []string{"<strong>1</strong> failed", "disk full", "Warning: 11 copies skipped"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(body, slm.SupersededMessage) {
		t.Error("superseded job listed")
	}
}

func TestPerformanceTabCopySpeed(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE users SET is_admin = TRUE`); err != nil {
		t.Fatal(err)
	}
	addPerfSample(perfSample{copied: 10 << 20, span: perfEvery})
	_, figure, _ := strings.Cut(e.request("GET", "/admin/perf", nil, true).Body.String(), "<strong>Copy speed</strong>")
	figure, _, _ = strings.Cut(figure, "</figure>")
	if !strings.Contains(figure, "peak 2.0 MiB/s") {
		t.Errorf("copy speed graph: %s", figure)
	}
}

func TestPerformanceTabRemainingTime(t *testing.T) {
	e := browserServer(t, "")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.files.DB.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET is_admin = TRUE`)
	exec(`INSERT INTO storages (id, kind, config) VALUES (91, 'local', '{}')`)
	for id, size := range map[int]int{901: 3 << 20, 902: 200 << 20, 903: 1} {
		exec(`INSERT INTO slm_generations (id, size, sha256, created_at, state, source_path) VALUES (?, ?, '', 1, 'ready', 'f')`, id, size)
	}
	jobs := 0
	add := func(n, generation int, state string) {
		t.Helper()
		for range n {
			jobs++
			key := strconv.Itoa(jobs)
			exec(`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, finished_at)
				VALUES (?, ?, 'copy', 91, 1, ?, 0, ?, ?)`, key, generation, state, key, time.Now().Unix()-1)
		}
	}
	want := func(left string) {
		t.Helper()
		body := e.request("GET", "/admin/perf", nil, true).Body.String()
		if !strings.Contains(body, "about <strong>"+left+"</strong> left") {
			_, got, _ := strings.Cut(body, "<h3>Copy jobs</h3>")
			t.Errorf("want %s left: %.900s", left, got)
		}
	}
	add(100, 901, "done") // 300 MiB in 5 minutes: 1 MiB/s and 1 file in 3 s
	add(3, 902, "pending")
	want("10m0s") // 600 MiB; by files it would be 9s
	add(397, 903, "pending")
	want("20m0s") // 400 files; by bytes it would be 10m
	exec(`UPDATE slm_generations SET size=0 WHERE id=901`)
	want("20m0s") // no byte rate
}

func TestRunJobDisabledWhilePolicyPaused(t *testing.T) {
	e := browserServer(t, "")
	exec := func(q string) {
		t.Helper()
		if _, err := e.files.DB.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET is_admin = TRUE`)
	exec(`INSERT INTO storages (id, kind, config, slm_only) VALUES (91, 'local', '{}', TRUE)`)
	p, err := slm.SavePolicy(t.Context(), e.files.DB, slm.Policy{Action: "mirror", DestinationID: 91})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slm.CreatePlan(t.Context(), e.files.DB, p, slm.PolicyEntries(t.Context(), e.files.DB, p)); err != nil {
		t.Fatal(err)
	}
	page := func() string { return e.request("GET", "/admin?tab=slm", nil, true).Body.String() }
	const enabled = `<button type="submit">Run job</button>`
	const disabled = `<button type="submit" disabled title="The policy is paused. Resume it first, then run the job.">Run job</button>`
	if body := page(); !strings.Contains(body, enabled) || strings.Contains(body, disabled) {
		t.Error("Run job of an enabled policy is not enabled")
	}
	if err := slm.SetPolicyEnabled(t.Context(), e.files.DB, p.ID, false); err != nil {
		t.Fatal(err)
	}
	if body := page(); !strings.Contains(body, disabled) || strings.Contains(body, enabled) {
		t.Error("Run job of a paused policy is not disabled with a reason")
	}
}
