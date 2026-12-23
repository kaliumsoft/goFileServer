package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPendingHomes(t *testing.T) {
	e := browserServer(t, "/cloud")
	ctx := t.Context()
	gone, err := e.users.Create(ctx, "gone", "", "", "gone-long-password", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.files.Put(ctx, gone.HomeStorageID, "photo.raw", strings.NewReader("raw"), 3, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Delete(ctx, gone.ID); err != nil {
		t.Fatal(err)
	}
	remove := fmt.Sprintf("/cloud/admin/pending/homes/%d/delete", gone.HomeStorageID)
	folder := filepath.Join(e.files.DataDir, "home/gone")
	if w := e.request("POST", remove, form(), true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(folder, "photo.raw")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(ctx, `UPDATE users SET is_admin = TRUE`); err != nil {
		t.Fatal(err)
	}
	page := e.request("GET", "/cloud/admin?tab=pending", nil, true).Body.String()
	for _, want := range []string{"home/gone", `action="` + remove + `"`, "1 (3 B)", "Permanently delete home/gone", `badge-pending">1<`} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q in %s", want, page)
		}
	}
	if w := e.request("POST", fmt.Sprintf("/cloud/admin/pending/homes/%d/delete", e.user.HomeStorageID), form(), true); w.Code != http.StatusBadRequest {
		t.Fatalf("home of an active account: %d", w.Code)
	}
	if w := e.request("POST", remove, form(), true); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/cloud/admin?tab=pending" {
		t.Fatalf("remove: %d %s", w.Code, w.Header().Get("Location"))
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatalf("folder still there: %v", err)
	}
	if page := e.request("GET", "/cloud/admin?tab=pending", nil, true).Body.String(); !strings.Contains(page, "Nothing to do") {
		t.Fatal("still listed")
	}
}
