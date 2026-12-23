package web

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"ncclone/internal/db"
)

func TestPerformanceTab(t *testing.T) {
	e := browserServer(t, "/cloud")
	if w := e.request("GET", "/cloud/admin/perf", nil, true); w.Code != http.StatusForbidden {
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
}
