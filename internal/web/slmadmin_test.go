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
	if err := e.files.DB.QueryRow(t.Context(), `INSERT INTO slm_policies (revision, enabled, priority, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies, grace_days) VALUES (1, TRUE, 0, 'old', '', '[]', 0, 'tier', '{}', 1, 14) RETURNING id`).Scan(&policyID); err != nil {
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
