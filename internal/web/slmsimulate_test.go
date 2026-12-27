package web

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestSLMSimulateJobSavesNothing(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	var policyID int64
	if err := e.files.DB.QueryRow(t.Context(), `INSERT INTO slm_policies (revision, enabled, priority, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies, grace_days) VALUES (1, TRUE, 0, '', '*.jpg', '[]', 0, 'mirror', '{}', 1, 14) RETURNING id`).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`INSERT INTO storages (id, kind, config) VALUES (91, 'local', '{}')`,
		`INSERT INTO filecache (storage_id, path, name, is_dir, size, mtime, storage_mtime, etag) VALUES (91, 'x.jpg', 'x.jpg', FALSE, 7, 0, 0, 'e')`} {
		if _, err := e.files.DB.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	var before int
	if err := e.files.DB.QueryRow(t.Context(), `SELECT COUNT(*) FROM slm_plans`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	simulate := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies/"+strconv.FormatInt(policyID, 10)+"/simulate", nil)
		r.Header.Set("Origin", "http://example.test")
		r.AddCookie(e.cookie)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w
	}
	w := simulate()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Nothing was saved or changed") {
		t.Fatalf("simulate: %d body=%s", w.Code, w.Body.String())
	}
	var after int
	if err := e.files.DB.QueryRow(t.Context(), `SELECT COUNT(*) FROM slm_plans`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("simulate saved a plan: before %d after %d", before, after)
	}
	if !strings.Contains(w.Body.String(), "1 files match, 7 bytes") {
		t.Fatalf("simulate totals: %s", w.Body.String())
	}
	// A file list that cannot be read is the server's fault, not the policy's.
	if _, err := e.files.DB.Exec(t.Context(), `ALTER TABLE filecache RENAME TO filecache_gone`); err != nil {
		t.Fatal(err)
	}
	if w := simulate(); w.Code != http.StatusInternalServerError || strings.TrimSpace(w.Body.String()) != "unavailable" {
		t.Fatalf("simulate without a file list: %d body=%s", w.Code, w.Body.String())
	}
}
