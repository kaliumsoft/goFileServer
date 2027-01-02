package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/dbtest"
)

func TestAppPreview(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KALIUMSTORAGE_ADMIN_USER", "admin")
	t.Setenv("KALIUMSTORAGE_ADMIN_PASSWORD", "correct-horse-battery")
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	ap, err := newServer(context.Background(), &config.Config{BaseURL: srv.URL, DataDir: dir}, dbtest.Open(t))
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	h = ap.handler
	e := &env{t: t, url: srv.URL, user: "admin", pass: "correct-horse-battery", dataDir: dir}

	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 800, 400))); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("PUT", davRoot+"/a.png", &img), 201)
	list := e.propfind("/a.png", "0")
	if !strings.Contains(list, "<nc:has-preview>true</nc:has-preview>") {
		t.Fatalf("has-preview: %s", list)
	}
	id := regexp.MustCompile(`<oc:fileid>(\d+)<`).FindStringSubmatch(list)[1]
	url := "/index.php/core/preview?fileId=" + id + "&x=200&y=200&a=1&mode=cover"
	got, _, err := image.DecodeConfig(strings.NewReader(e.expect(e.do("GET", url, nil), 200)))
	if err != nil || got.Width != 256 || got.Height != 128 {
		t.Fatalf("preview %dx%d %v", got.Width, got.Height, err)
	}
	anon := &env{t: t, url: srv.URL}
	anon.expect(anon.do("GET", url, nil), 401)
	e.expect(e.do("GET", "/index.php/core/preview?fileId=999999", nil), 404)
}
