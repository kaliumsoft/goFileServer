package web

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestSLMAdminPolicyAPI(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/api/admin/slm/policies", nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin policy list: %d", w.Code)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/api/admin/slm/policies", nil, true); w.Code != http.StatusOK || w.Body.String() != "[]\n" {
		t.Fatalf("empty policy list: %d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies", strings.NewReader(`{"action":"tier","glob":"*.jpg","minimum_copies":2,"destination_storage_id":1}`))
	r.AddCookie(e.cookie)
	r.Header.Set("Origin", "http://example.test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Action":"tier"`) {
		t.Fatalf("policy save: %d %s", w.Code, w.Body)
	}
}

func TestSLMAdminPolicyFormRedirectsAndAcceptsPrefix(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies", strings.NewReader("action=tier&path_prefix=photos&grace_days=14&destination_storage_id=1"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(e.cookie)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin?tab=slm" {
		t.Fatalf("form save: %d location=%q body=%s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
}

func TestSLMAdminEditsPolicyAndRemovesPendingPreview(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	var policyID int64
	if err := e.files.DB.QueryRow(t.Context(), `INSERT INTO slm_policies (revision, enabled, priority, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies, grace_days, trash_days) VALUES (1, TRUE, 0, 'old', '', '[]', 0, 'tier', '{}', 1, 14, 0) RETURNING id`).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies/"+strconv.FormatInt(policyID, 10), strings.NewReader("action=mirror&glob=*.jpg&priority=2&minimum_copies=1&grace_days=14&destination_storage_id=1"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(e.cookie)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("edit policy: %d %s", w.Code, w.Body.String())
	}
	var glob, prefix string
	if err := e.files.DB.QueryRow(t.Context(), `SELECT glob, path_prefix FROM slm_policies WHERE id = ?`, policyID).Scan(&glob, &prefix); err != nil || glob != "*.jpg" || prefix != "" {
		t.Fatalf("edited policy: glob=%q prefix=%q err=%v", glob, prefix, err)
	}
	var trashDays int
	if err := e.files.DB.QueryRow(t.Context(), `SELECT trash_days FROM slm_policies WHERE id = ?`, policyID).Scan(&trashDays); err != nil || trashDays != 0 {
		t.Fatalf("an edit without trash_days changed it to %d: %v", trashDays, err)
	}
	var planID int64
	if err := e.files.DB.QueryRow(t.Context(), `INSERT INTO slm_plans (policy_id, policy_revision, scope_digest, summary) VALUES (?, 1, 'digest', '[]') RETURNING id`, policyID).Scan(&planID); err != nil {
		t.Fatal(err)
	}
	r = httptest.NewRequest("POST", "http://example.test/api/admin/slm/plans/"+strconv.FormatInt(planID, 10)+"/delete", nil)
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(e.cookie)
	w = httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("delete preview: %d %s", w.Code, w.Body.String())
	}
}

func TestSLMAdminMirrorDestinations(t *testing.T) {
	e := browserServer(t, "")
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(t.Context(), `INSERT INTO storages (id,kind,config,slm_only) VALUES (91,'local','{}',TRUE),(92,'local','{}',TRUE)`); err != nil {
		t.Fatal(err)
	}
	post := func(path, content, body string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", content)
		r.Header.Set("Origin", "http://example.test")
		r.AddCookie(e.cookie)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("save: %d %s", w.Code, w.Body)
		}
	}
	post("", "application/json", `{"action":"mirror","minimum_copies":1,"destinations":[{"storage_id":92,"prefix":"two","priority":2,"role":"optional"},{"storage_id":91,"prefix":"one","priority":1,"role":"required"}]}`, 200)
	var id int64
	if err := e.files.DB.QueryRow(t.Context(), `SELECT policy_id FROM slm_policy_destinations WHERE priority=1 AND storage_id=91 AND prefix='one'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	page := e.request("GET", "/admin?tab=slm", nil, true)
	for _, part := range []string{`value="two"`, `value="optional" selected`, `Add destination`} {
		if !strings.Contains(page.Body.String(), part) {
			t.Errorf("missing %s", part)
		}
	}
	path := "/" + strconv.FormatInt(id, 10)
	body := "action=mirror&destination_storage_id=92&destination_prefix=two&destination_role=required&destination_storage_id=91&destination_prefix=one&destination_role=required&minimum_copies="
	post(path, "application/x-www-form-urlencoded", body+"1", 400)
	post(path, "application/x-www-form-urlencoded", body+"3", 400)
	post(path, "application/x-www-form-urlencoded", body+"2", 303)
	var count int
	if err := e.files.DB.QueryRow(t.Context(), `SELECT COUNT(*) FROM slm_policy_destinations WHERE policy_id=? AND role='required' AND ((priority=1 AND storage_id=92) OR (priority=2 AND storage_id=91))`, id).Scan(&count); err != nil || count != 2 {
		t.Fatalf("reordered destinations: %d %v", count, err)
	}
	// A removed destination that still holds a copy gets its own Delete form.
	for _, q := range []string{
		`INSERT INTO slm_generations (id, size, sha256, created_at, state) VALUES (900, 5, '', 1, 'ready')`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, policy_id, destination_prefix)
			SELECT 'gone', 900, 'copy', 91, 1, 'done', 0, 'gone/a', ?, 'gone'`,
		`INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state) VALUES (900, 91, 'gone/a', '', 'replica', 'verified')`,
	} {
		var args []any
		if strings.Contains(q, "?") {
			args = append(args, id)
		}
		if _, err := e.files.DB.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	page = e.request("GET", "/admin?tab=slm", nil, true)
	for _, part := range []string{`/cleanup`, `value="gone"`, `1 copy, 5 bytes`, `1 retained replicas (5 bytes)`} {
		if !strings.Contains(page.Body.String(), part) {
			t.Errorf("missing %s", part)
		}
	}
}

func TestSLMAdminPolicyJSON(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies", strings.NewReader(`{"action":"tier","glob":"*.jpg","minimum_copies":2,"destination_storage_id":1}`))
	r.AddCookie(e.cookie)
	r.Header.Set("Origin", "http://example.test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("policy save: %d %s", w.Code, w.Body)
	}
	if w := e.request("GET", "/api/admin/slm/policies/1", nil, true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Action":"tier"`) || !strings.Contains(w.Body.String(), `"Glob":"*.jpg"`) {
		t.Fatalf("policy json: %d %s", w.Code, w.Body)
	}
	if w := e.request("GET", "/api/admin/slm/policies/99", nil, true); w.Code != http.StatusNotFound {
		t.Fatalf("missing policy json: %d", w.Code)
	}
	if w := e.request("GET", "/api/admin/slm/policies/1", nil, false); w.Code == http.StatusOK {
		t.Fatalf("anonymous policy json served: %d", w.Code)
	}
}
