package web

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"kaliumstorage/internal/vfs"
)

func TestVersionListDownloadDelete(t *testing.T) {
	e := browserServer(t, "")
	for i, body := range []string{"one", "two!"} {
		if _, _, err := e.web.FS.Put(t.Context(), e.user, "a.txt", strings.NewReader(body), int64(len(body)), int64(i+1), "", vfsNoCond); err != nil {
			t.Fatal(err)
		}
	}
	// The link on the file list must open the file, also inside a folder.
	if _, err := e.web.FS.Mkdir(t.Context(), e.user, "sub dir"); err != nil {
		t.Fatal(err)
	}
	for i, body := range []string{"one", "two!"} {
		if _, _, err := e.web.FS.Put(t.Context(), e.user, "sub dir/b&c.txt", strings.NewReader(body), int64(len(body)), int64(i+1), "", vfsNoCond); err != nil {
			t.Fatal(err)
		}
	}
	page := e.request("GET", "/?dir="+url.QueryEscape("sub dir"), nil, true).Body.String()
	link := regexp.MustCompile(`href="(/versions\?path=[^"]*)"`).FindStringSubmatch(page)
	if link == nil {
		t.Fatal("no versions link")
	}
	if got := e.request("GET", html.UnescapeString(link[1]), nil, true).Body.String(); !strings.Contains(got, "Restore this version") {
		t.Fatalf("%s shows no version", link[1])
	}
	list := func() (rows []struct{ ID int64 }) {
		t.Helper()
		w := e.request("GET", "/versions/list?path=a.txt", nil, true)
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return rows
	}
	if p := e.request("GET", "/versions/list?path=a.txt", nil, true).Body.String(); strings.Contains(p, "keep") {
		t.Fatalf("own version list: %s", p)
	}
	rows := list()
	if len(rows) != 1 {
		t.Fatalf("versions: %v", rows)
	}
	id := strconv.FormatInt(rows[0].ID, 10)
	if w := e.request("GET", "/versions/download?path=a.txt&version="+id, nil, true); w.Code != http.StatusOK || w.Body.String() != "one" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("download: %d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Disposition"))
	}
	remove := func(origin string) int {
		r := httptest.NewRequest("POST", "http://example.test/versions/delete", strings.NewReader(url.Values{"path": {"a.txt"}, "version": {id}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		r.AddCookie(e.cookie)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w.Code
	}
	if c := remove("http://elsewhere.test"); c != http.StatusForbidden {
		t.Fatalf("cross origin delete: %d", c)
	}
	if c := remove("http://example.test"); c != http.StatusNoContent || len(list()) != 0 {
		t.Fatalf("delete: %d", c)
	}
}

// A read-only file shows why its older versions are closed, instead of a link that fails.
func TestReadOnlyFileExplainsClosedVersions(t *testing.T) {
	e := browserServer(t, "")
	bob, err := e.users.Create(t.Context(), "bob", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"one", "two!"} {
		if _, _, err := e.web.FS.Put(t.Context(), bob, "his.txt", strings.NewReader(body), int64(len(body)), 0, "", vfsNoCond); err != nil {
			t.Fatal(err)
		}
	}
	sh, err := e.web.FS.CreateShare(t.Context(), bob, "his.txt", "user", "alice", vfs.Read, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	const closed, link = `aria-disabled="true" title="Older versions need edit rights on this file."`, `href="/versions?path=his.txt"`
	if p := e.request("GET", "/", nil, true).Body.String(); !strings.Contains(p, closed) || strings.Contains(p, link) {
		t.Fatalf("read-only file list: %s", p)
	}
	for _, p := range []string{"/versions/list?path=his.txt", "/versions/download?path=his.txt&version=1"} {
		if w := e.request("GET", p, nil, true); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	if err := e.web.FS.UpdateSharePermissions(t.Context(), bob, sh.ID, vfs.Read|vfs.Update); err != nil {
		t.Fatal(err)
	}
	if p := e.request("GET", "/", nil, true).Body.String(); strings.Contains(p, closed) || !strings.Contains(p, link) {
		t.Fatalf("editable file list: %s", p)
	}
	if p := e.request("GET", "/versions/list?path=his.txt", nil, true).Body.String(); !strings.Contains(p, `"keep":"Only the owner of this shared file can delete its older versions."`) {
		t.Fatalf("recipient's version list: %s", p)
	}
}

func TestVersionRestoreQuotaResponse(t *testing.T) {
	e := browserServer(t, "")
	for _, body := range []string{"0123456789", "x"} {
		if _, _, err := e.web.FS.Put(t.Context(), e.user, "a.txt", strings.NewReader(body), int64(len(body)), 0, "", vfsNoCond); err != nil {
			t.Fatal(err)
		}
	}
	_, vs, err := e.web.FS.Versions(t.Context(), e.user, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.web.Files.DB.Exec(t.Context(), "UPDATE users SET quota=1 WHERE id=?", e.user.ID); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://example.test/versions/restore", strings.NewReader(url.Values{"path": {"a.txt"}, "version": {strconv.FormatInt(vs[0].ID, 10)}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://example.test")
	r.Header.Set("Accept", "application/json")
	r.AddCookie(e.cookie)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "quota exceeded") {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
}
