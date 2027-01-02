package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/files"
	"kaliumstorage/internal/vfs"
)

func TestListingFiltersSortsAndPages(t *testing.T) {
	var kids []*vfs.Node
	kids = append(kids,
		&vfs.Node{Entry: &files.Entry{Name: "b.txt", Size: 20, MTime: 1}},
		&vfs.Node{Entry: &files.Entry{Name: "A.txt", Size: 5, MTime: 3}},
		&vfs.Node{Entry: &files.Entry{Name: "zdir", IsDir: true, MTime: 2}},
		&vfs.Node{Entry: &files.Entry{Name: "adir", IsDir: true, MTime: 9}},
	)
	names := func(rows []*vfs.Node) string {
		var out []string
		for _, r := range rows {
			out = append(out, r.Entry.Name)
		}
		return strings.Join(out, ",")
	}
	rows, total, pages := listing(kids, "", "name", false, 1)
	if got := names(rows); got != "adir,zdir,A.txt,b.txt" || total != 4 || pages != 1 {
		t.Fatalf("name sort: %s total %d pages %d", got, total, pages)
	}
	rows, _, _ = listing(kids, "", "size", true, 1)
	if got := names(rows); got != "zdir,adir,b.txt,A.txt" {
		t.Fatalf("size desc, folders still first: %s", got)
	}
	rows, _, _ = listing(kids, "dir", "mtime", false, 1)
	if got := names(rows); got != "zdir,adir" {
		t.Fatalf("filter: %s", got)
	}
	var many []*vfs.Node
	for i := 0; i < pageSize*2+5; i++ {
		many = append(many, &vfs.Node{Entry: &files.Entry{Name: fmt.Sprintf("f%04d", i)}})
	}
	rows, total, pages = listing(many, "", "name", false, 3)
	if len(rows) != 5 || total != pageSize*2+5 || pages != 3 {
		t.Fatalf("last page: %d rows, total %d, pages %d", len(rows), total, pages)
	}
	if rows, _, _ = listing(many, "", "name", false, 99); len(rows) != 5 {
		t.Fatalf("page past the end not clamped: %d rows", len(rows))
	}
}

func TestDeleteAllJobRemovesMatchingItemsOnly(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.web.FS.Mkdir(ctx, e.user, "d"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"d/file1", "d/file2", "d/other"} {
		if _, _, err := e.web.FS.Put(ctx, e.user, name, strings.NewReader("x"), 1, 0, "", vfs.Conditions{}); err != nil {
			t.Fatal(err)
		}
	}
	if w := e.request("POST", "/jobs", strings.NewReader(`{"op":"delete","paths":["d/file1"]}`), true); w.Code != http.StatusBadRequest {
		t.Fatalf("delete without all: %d", w.Code)
	}
	if w := e.request("POST", "/jobs", strings.NewReader(`{"op":"move","all":true,"dest":"d"}`), true); w.Code != http.StatusBadRequest {
		t.Fatalf("all without delete: %d", w.Code)
	}
	body := `{"op":"delete","all":true,"dest":"d","q":"FILE","conflict":"skip"}`
	if w := e.request("POST", "/jobs", strings.NewReader(body), true); w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var last string
	for i := 0; i < 100; i++ {
		last = e.request("GET", "/jobs", nil, true).Body.String()
		if strings.Contains(last, `"state":"done"`) || strings.Contains(last, `"state":"failed"`) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(last, `"state":"done"`) {
		t.Fatalf("job did not finish: %s", last)
	}
	_, kids, err := e.web.FS.Children(ctx, e.user, "d")
	if err != nil || len(kids) != 1 || kids[0].Entry.Name != "other" {
		t.Fatalf("after delete-all: %v, %d kids", err, len(kids))
	}
}
