package web

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ncclone/internal/logs"
)

func TestQuarantineTierActions(t *testing.T) {
	e := browserServer(t, "")
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(t.Context(), `INSERT INTO slm_generations(id,size,sha256,created_at,state,source_storage_id,source_path,source_etag,source_file_id)
		VALUES (900,3,'x',0,'ready',1,'gone.txt','e',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(t.Context(), `INSERT INTO slm_copies(id,generation_id,storage_id,object_key,object_version,role,state)
		VALUES (900,900,1,'k','','tier','quarantined'),(901,900,1,'r','','replica','quarantined')`); err != nil {
		t.Fatal(err)
	}
	do := func(method, target, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://example.test"+target, strings.NewReader(body))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.AddCookie(e.cookie)
		ctx, _ := logs.WithRequest(r.Context(), "192.0.2.7") // as the access log does around the handler
		r = r.WithContext(ctx)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w
	}
	page := do("GET", "/admin?tab=quarantine", "", "").Body.String()
	for _, want := range []string{`id="tier-select-all"`, `class="tier-pick" value="900"`, `data-tier-action="restore"`, `data-tier-action="discard"`, `title="Backup copy:`} {
		if !strings.Contains(page, want) {
			t.Errorf("admin page has no %s", want)
		}
	}
	const restore, discard = "/api/admin/slm/quarantine/tier/restore", "/api/admin/slm/quarantine/tier/discard"
	if w := do("POST", discard, "http://other.test", "[900]"); w.Code != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", w.Code)
	}
	w := do("POST", restore, "http://example.test", "[900,901]")
	want := `[{"id":900,"ok":false,"error":"source not available"},{"id":901,"ok":false,"error":"not a quarantined tier copy"}]`
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	var lines bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lines, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	if w := do("POST", discard, "http://example.test", "[901,900]"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `{"id":900,"ok":true}`) {
		t.Fatalf("discard: %d %s", w.Code, w.Body.String())
	}
	for _, msg := range []string{"quarantined tier copy discarded", "quarantined tier copy action failed"} {
		if want := `msg="` + msg + `" ip=192.0.2.7 user=` + e.user.Username + " "; !strings.Contains(lines.String(), want) {
			t.Errorf("log has no %s: %s", want, lines.String())
		}
	}
	var left int
	if err := e.files.DB.QueryRow(t.Context(), `SELECT COUNT(*) FROM slm_copies WHERE id=901 AND state='quarantined'`).Scan(&left); err != nil || left != 1 {
		t.Fatalf("replica row: %d %v", left, err)
	}
}
