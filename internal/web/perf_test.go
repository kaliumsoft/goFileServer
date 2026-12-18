package web

import (
	"net/http"
	"strings"
	"testing"

	"ncclone/internal/db"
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
