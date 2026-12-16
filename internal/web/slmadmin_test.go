package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSLMAdminPolicyAPI(t *testing.T) {
	e := browserServer(t, "")
	if w := e.request("GET", "/api/admin/slm/policies", nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin policy list: %d", w.Code)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/api/admin/slm/policies", nil, true); w.Code != http.StatusOK || w.Body.String() != "[]\n" {
		t.Fatalf("empty policy list: %d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies", strings.NewReader(`{"action":"tier","glob":"*.jpg","minimum_copies":2}`))
	r.AddCookie(e.cookie)
	r.Header.Set("Origin", "http://example.test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Action":"tier"`) {
		t.Fatalf("policy save: %d %s", w.Code, w.Body)
	}
}
