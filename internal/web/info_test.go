package web

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestPageNumbers(t *testing.T) {
	for _, c := range []struct {
		page, pages int
		want        []int
	}{
		{1, 2, []int{1, 2}},
		{1, 25, []int{1, 2, 3, 0, 23, 24, 25}},
		{12, 25, []int{1, 2, 3, 0, 11, 12, 13, 0, 23, 24, 25}},
		{5, 9, []int{1, 2, 3, 4, 5, 6, 7, 8, 9}},
	} {
		if got := pageNumbers(c.page, c.pages); !reflect.DeepEqual(got, c.want) {
			t.Errorf("pageNumbers(%d, %d) = %v, want %v", c.page, c.pages, got, c.want)
		}
	}
}

func TestItemInfo(t *testing.T) {
	e := browserServer(t, "")
	if _, _, err := e.web.FS.Put(t.Context(), e.user, "a.txt", strings.NewReader("data"), 4, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/info?path=a.txt", nil, false); w.Code != http.StatusForbidden {
		t.Fatalf("without a session: %d", w.Code)
	}
	if w := e.request("GET", "/info?path=missing", nil, true); w.Code != http.StatusNotFound {
		t.Fatalf("missing item: %d", w.Code)
	}
	w := e.request("GET", "/info?path=a.txt", nil, true)
	var rows [][2]string
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	got := map[string]string{}
	for _, row := range rows {
		got[row[0]] = row[1]
	}
	if got["Size"] != "4 B (4 bytes)" || got["Type"] != "File" || got["Shared by you"] != "not shared" {
		t.Fatalf("info: %v", got)
	}
}
