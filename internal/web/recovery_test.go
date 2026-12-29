package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"ncclone/internal/vfs"
)

func TestRecoveryTab(t *testing.T) {
	e := browserServer(t, "")
	do := func(method, target, origin string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://example.test"+target, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.AddCookie(e.cookie)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w
	}
	if _, _, err := e.web.FS.Put(t.Context(), e.user, "gone.txt", strings.NewReader("abc"), 3, 0, "", vfs.Conditions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.web.FS.Delete(t.Context(), e.user, "gone.txt", vfs.Conditions{}); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := e.files.DB.QueryRow(t.Context(), `SELECT id FROM trash`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	restore := "/admin/recovery/trash/" + strconv.FormatInt(id, 10) + "/restore"
	posts := []string{restore, "/admin/recovery/trash/purge", "/admin/recovery/versions/purge"}
	form := url.Values{"space": {"0"}, "before": {"0"}, "id": {strconv.FormatInt(id, 10)}}
	for _, p := range posts {
		if w := do("POST", p, "http://example.test", form); w.Code != http.StatusForbidden {
			t.Fatalf("non-admin %s: %d", p, w.Code)
		}
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	for _, p := range posts {
		if w := do("POST", p, "http://other.test", form); w.Code != http.StatusForbidden {
			t.Fatalf("foreign origin %s: %d", p, w.Code)
		}
	}
	for tab, want := range map[string]string{
		"recovery": `action="/admin/recovery/trash/`, "recovery&view=versions": "No older versions",
		"recovery&view=mirror": "Mirror trash is empty", "quarantine": "Nothing quarantined",
		"recovery&preview=1&id=" + strconv.FormatInt(id, 10): `data-confirm="Permanently delete 1 item(s), 3 B`,
	} {
		w := do("GET", "/admin?tab="+tab, "", nil)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d, no %q", tab, w.Code, want)
		}
	}
	w := do("POST", restore, "http://example.test", url.Values{"space": {"0"}})
	to := w.Header().Get("Location")
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(to, "/admin?tab=recovery&view=trash&space=0&landed=User%3A+alice%2C+admin_restored-") {
		t.Fatalf("restore: %d %s %s", w.Code, to, w.Body.String())
	}
	if body := do("GET", to, "", nil).Body.String(); !strings.Contains(body, "Restored to User: alice, admin_restored-") {
		t.Fatal("page does not say where the item landed")
	}
}
