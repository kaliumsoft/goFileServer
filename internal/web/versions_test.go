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
