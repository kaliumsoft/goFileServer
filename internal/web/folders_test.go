package web

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestAdminGroupFolders(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	post := func(path string, kv ...string) int { return e.request("POST", path, form(kv...), true).Code }
	page := func() string { return e.request("GET", "/admin?tab=folders", nil, true).Body.String() }

	if c := post("/admin/groups", "name", "staff"); c != http.StatusSeeOther {
		t.Fatalf("create group: %d", c)
	}
	gs, _ := e.users.Groups(ctx)
	gid := strconv.FormatInt(gs[0].ID, 10)

	if c := post("/admin/folders", "name", "Shared", "quota_gb", "1"); c != http.StatusSeeOther {
		t.Fatalf("create folder: %d", c)
	}
	if c := post("/admin/folders", "name", "Shared"); c != http.StatusBadRequest {
		t.Fatalf("duplicate name: %d", c)
	}
	if c := post("/admin/folders", "name", "a/b"); c != http.StatusBadRequest {
		t.Fatalf("slash in name: %d", c)
	}
	if c := post("/admin/folders", "name", "Q", "quota_gb", "abc"); c != http.StatusBadRequest {
		t.Fatalf("bad quota: %d", c)
	}
	p := page()
	m := regexp.MustCompile(`/admin/folders/(\d+)/delete`).FindStringSubmatch(p)
	if m == nil || !strings.Contains(p, "nobody sees it") || !strings.Contains(p, "0 B of 1.0 GiB") {
		t.Fatalf("folder list: %s", p)
	}
	id := m[1]
	if c := post("/admin/folders/"+id, "name", "Shared", "quota_gb", "1", "g_"+gid, "on"); c != http.StatusSeeOther {
		t.Fatalf("give read access: %d", c)
	}
	if p := page(); !strings.Contains(p, "staff (read-only)") {
		t.Fatalf("read-only group not shown: %s", p)
	}
	if c := post("/admin/folders/"+id, "name", "Renamed", "g_"+gid, "on", "w_"+gid, "on"); c != http.StatusSeeOther {
		t.Fatalf("give write access: %d", c)
	}
	if p := page(); !strings.Contains(p, "Renamed") || strings.Contains(p, "staff (read-only)") || !strings.Contains(p, "staff") {
		t.Fatalf("write access or rename not shown: %s", p)
	}
	if c := post("/admin/folders/"+id, "name", "Renamed", "all_users", "on"); c != http.StatusSeeOther {
		t.Fatalf("give all users read access: %d", c)
	}
	if p := page(); !strings.Contains(p, `name="all_users" checked`) || strings.Contains(p, `name="g_`+gid+`" checked`) ||
		!strings.Contains(p, "All users (read-only)") || strings.Contains(p, "nobody sees it") {
		t.Fatalf("all users access not shown or group access remains: %s", p)
	}
	if c := post("/admin/folders/"+id, "name", "Renamed", "all_users", "on", "all_write", "on"); c != http.StatusSeeOther {
		t.Fatalf("give all users write access: %d", c)
	}
	if p := page(); !strings.Contains(p, `name="all_write" checked`) || strings.Contains(p, "All users (read-only)") {
		t.Fatalf("all users write access not shown: %s", p)
	}
	if c := post("/admin/folders/" + id + "/delete"); c != http.StatusSeeOther {
		t.Fatalf("delete folder: %d", c)
	}
	if !strings.Contains(page(), "No group folders yet") {
		t.Fatal("folder still listed")
	}
	if c := post("/admin/folders/" + id + "/delete"); c != http.StatusBadRequest {
		t.Fatalf("delete twice: %d", c)
	}
}
