package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/slm"
)

func TestPerformanceTab(t *testing.T) {
	e := browserServer(t, "/cloud")
	if w := e.request("GET", "/cloud/admin/perf", nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", w.Code)
	}
	if w := e.request("POST", "/cloud/admin/perf/jobs/1/ack", nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin acknowledgement: %d", w.Code)
	}
	if w := e.request("POST", "/cloud/admin/perf/ack-all", nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin acknowledge all: %d", w.Code)
	}
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE users SET is_admin = TRUE`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO storages (id, kind, config) VALUES (91, 'local', '{}')`,
		`INSERT INTO slm_generations (id, size, sha256, created_at, state, source_path) VALUES (900, 3000, '', 1, 'ready', 'big.bin')`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, finished_at)
			VALUES ('d', 900, 'copy', 91, 1, 'done', 0, 'a', 9999999999)`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, started_at)
			VALUES ('r', 900, 'copy', 91, 1, 'running', 0, 'b', 1700000000)`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, last_error)
			VALUES ('f', 900, 'copy', 91, 1, 'failed', 0, 'c', 'disk full')`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, last_error, finished_at)
			VALUES ('p', 900, 'tier', 91, 1, 'pending', 0, 'd', 'storage 93: create /disk/.ncc/accept-empty to accept it as it is', 1700000010)`,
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
	perfMu.Lock()
	previous := perfRequestErrors
	perfRequestErrors = nil
	perfMu.Unlock()
	t.Cleanup(func() {
		perfMu.Lock()
		perfRequestErrors = previous
		perfMu.Unlock()
	})
	recordPerfRequestError(errors.New("storage 92: create /other/.ncc/accept-empty to accept it as it is"))
	for _, path := range []string{"/cloud/admin?tab=perf", "/cloud/admin/perf"} {
		w := e.request("GET", path, nil, true)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, w.Code)
		}
		body := w.Body.String()
		if strings.Contains(body, "/storages/91/accept-empty") || strings.Contains(body, "(started )") {
			t.Errorf("%s: wrong storage action or empty start time", path)
		}
		for _, want := range []string{"<strong>1</strong> running", "<strong>1</strong> failed", "big.bin", "disk full", "about <strong>", "<polyline", " ms</td>",
			"2023-11-14T22:13:20Z", "2023-11-14T22:13:30Z", `action="/cloud/admin/storages/93/accept-empty"`,
			`action="/cloud/admin/storages/92/accept-empty"`, "<h3>Server</h3>"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %s", path, want)
			}
		}
	}

	const path = "/cloud/admin/perf"
	page := func() string { return e.request("GET", path, nil, true).Body.String() }
	find := func(html, errorText string) []string {
		re := regexp.MustCompile(`(?s)<li>.*?` + regexp.QuoteMeta(errorText) + `.*?<form method="post" action="(/cloud/admin/perf/jobs/[0-9]+/ack)"[^>]*>\s*<input type="hidden" name="failure" value="([a-f0-9]+)"`)
		return re.FindStringSubmatch(html)
	}
	m := find(page(), "disk full")
	if m == nil {
		t.Fatal("missing acknowledgement form")
	}
	ack := func(form []string) *httptest.ResponseRecorder {
		return e.request("POST", form[1], strings.NewReader("failure="+form[2]), true)
	}
	first := ack(m)
	if first.Code != http.StatusOK {
		t.Fatalf("acknowledge: %d", first.Code)
	}
	if strings.Contains(first.Body.String(), "disk full") {
		t.Fatalf("acknowledged error remained in response: %s", first.Body.String())
	}
	if body := first.Body.String(); strings.Contains(body, "disk full") || !strings.Contains(body, "storage 93:") {
		t.Fatalf("wrong in-place fragment after acknowledgement: %s", body)
	}
	m = find(first.Body.String(), "storage 93:")
	if m == nil {
		t.Fatal("missing next acknowledgement form")
	}
	second := ack(m)
	if second.Code != http.StatusOK || strings.Contains(second.Body.String(), "storage 93:") || strings.Contains(second.Body.String(), "disk full") {
		t.Fatalf("acknowledge next error: %d %s", second.Code, second.Body.String())
	}
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE slm_jobs SET attempts=attempts+1 WHERE dedupe_key='p'`); err != nil {
		t.Fatal(err)
	}
	if ack(m).Code != http.StatusBadRequest || !strings.Contains(page(), "storage 93:") {
		t.Fatal("stale acknowledgement hid retry or changed history")
	}

	if strings.Contains(page(), "Acknowledge all") {
		t.Error("acknowledge all offered for a single error")
	}
	if _, err := e.files.DB.Exec(t.Context(), `DELETE FROM slm_job_error_ack`); err != nil {
		t.Fatal(err)
	}
	fingerprints := regexp.MustCompile(`name="failure" value="([a-f0-9]+)"`)
	shown := func(html string) url.Values {
		v := url.Values{}
		for _, m := range fingerprints.FindAllStringSubmatch(html, -1) {
			v.Add("failure", m[1])
		}
		return v
	}
	ackAll := func(v url.Values) string {
		w := e.request("POST", "/cloud/admin/perf/ack-all", strings.NewReader(v.Encode()), true)
		if w.Code != http.StatusOK {
			t.Fatalf("acknowledge all: %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	bulk := regexp.MustCompile(`(?s)action="/cloud/admin/perf/ack-all".*?Acknowledge all</button>`).FindString(page())
	old := shown(bulk)
	if len(old["failure"]) != 2 {
		t.Fatalf("acknowledge all form: %q", bulk)
	}
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE slm_jobs SET attempts=attempts+1 WHERE dedupe_key='p'`); err != nil {
		t.Fatal(err)
	}
	left := ackAll(old)
	if strings.Contains(left, "disk full") || !strings.Contains(left, "storage 93:") {
		t.Fatalf("acknowledge all with a changed error: %s", left)
	}
	if body := ackAll(shown(left)); body != "" {
		t.Fatalf("errors left after acknowledge all: %s", body)
	}
	var jobs int
	if err := e.files.DB.QueryRow(t.Context(), `SELECT COUNT(*) FROM slm_jobs`).Scan(&jobs); err != nil || jobs != 4 {
		t.Fatalf("job history changed: %d %v", jobs, err)
	}
}

func TestPerformanceLatestErrors(t *testing.T) {
	e := browserServer(t, "/cloud")
	exec := func(q string, args ...any) {
		if _, err := e.files.DB.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE users SET is_admin = TRUE`)
	exec(`INSERT INTO storages (id, kind, config) VALUES (91, 'local', '{}')`)
	exec(`INSERT INTO slm_generations (id, size, sha256, created_at, state, source_path) VALUES (900, 3000, '', 1, 'ready', 'big.bin')`)
	job := func(key, message string, finished int) {
		exec(`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, last_error, finished_at)
			VALUES (?, 900, 'copy', 91, 1, 'failed', 0, ?, ?, ?)`, key, key, message, finished)
	}
	for i := 1; i <= 12; i++ {
		job(fmt.Sprintf("e%d", i), fmt.Sprintf("real error %02d", i), 100+i)
	}
	for i := range 3 {
		job(fmt.Sprintf("s%d", i), "source superseded", 200+i)
	}

	messages := regexp.MustCompile(`<p>big\.bin: ([^<]*)</p>`)
	fingerprints := regexp.MustCompile(`(?s)action="/cloud/admin/perf/jobs/[0-9]+/ack"[^>]*>\s*<input type="hidden" name="failure" value="([a-f0-9]+)"`)
	check := func(html string, newest, oldest int) {
		t.Helper()
		var got, want []string
		for _, m := range messages.FindAllStringSubmatch(html, -1) {
			got = append(got, m[1])
		}
		for i := newest; i >= oldest; i-- {
			want = append(want, fmt.Sprintf("real error %02d", i))
		}
		if !slices.Equal(got, want) {
			t.Fatalf("latest errors: got %q, want %q", got, want)
		}
	}
	ackShown := func(html string) string {
		v := url.Values{}
		for _, m := range fingerprints.FindAllStringSubmatch(html, -1) {
			v.Add("failure", m[1])
		}
		w := e.request("POST", "/cloud/admin/perf/ack-all", strings.NewReader(v.Encode()), true)
		if w.Code != http.StatusOK {
			t.Fatalf("acknowledge all: %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	first := e.request("GET", "/cloud/admin/perf", nil, true).Body.String()
	check(first, 12, 3)
	older := ackShown(first)
	check(older, 2, 1)
	if body := ackShown(older); body != "" {
		t.Fatalf("errors left: %s", body)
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

func TestPerformanceTabStoppedTierJobsAreNotFailures(t *testing.T) {
	e := browserServer(t, "")
	for _, q := range []string{
		`UPDATE users SET is_admin = TRUE`,
		`INSERT INTO storages (id, kind, config) VALUES (91, 'local', '{}')`,
		`INSERT INTO slm_generations (id, size, sha256, created_at, state, source_path) VALUES (901, 1, '', 1, 'ready', 'f')`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, last_error)
			VALUES ('a', 901, 'tier', 91, 1, 'failed', 0, 'a', '` + slm.TierStoppedMessage + `'), ('b', 901, 'tier', 91, 1, 'failed', 0, 'b', 'disk broke')`,
	} {
		if _, err := e.files.DB.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	body := e.request("GET", "/admin/perf", nil, true).Body.String()
	if !strings.Contains(body, "<strong>1</strong> failed") || strings.Contains(body, slm.TierStoppedMessage) || !strings.Contains(body, "disk broke") || strings.Contains(body, "skipped because") {
		t.Error(body)
	}
}
