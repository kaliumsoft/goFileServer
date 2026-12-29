package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"ncclone/internal/config"
	"ncclone/internal/dbtest"
)

func TestDirectLink(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NCCLONE_ADMIN_USER", "admin")
	t.Setenv("NCCLONE_ADMIN_PASSWORD", "correct-horse-battery")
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
	anon := &env{t: t, url: srv.URL}

	e.expect(e.do("PUT", davRoot+"/v.mp4", strings.NewReader("0123456789")), 201)
	id := regexp.MustCompile(`<oc:fileid>(\d+)<`).FindStringSubmatch(e.propfind("/v.mp4", "0"))[1]
	ask := func(who *env, code int) string {
		return who.expect(who.do("POST", "/ocs/v2.php/apps/dav/api/v1/direct?format=json", strings.NewReader("fileId="+id),
			"Content-Type", "application/x-www-form-urlencoded", "OCS-APIRequest", "true"), code)
	}
	ask(anon, 401)
	var res struct {
		Ocs struct{ Data struct{ URL string } }
	}
	if err := json.Unmarshal([]byte(ask(e, 200)), &res); err != nil {
		t.Fatal(err)
	}
	p := strings.TrimPrefix(res.Ocs.Data.URL, srv.URL)
	if got := anon.expect(anon.do("GET", p, nil, "Range", "bytes=2-4"), 206); got != "234" {
		t.Fatalf("range: %q", got)
	}
	anon.expect(anon.do("GET", "/remote.php/direct/nothing", nil), 404)
	for _, secret := range []string{p, "/files/direct/secret", "/remote.php/direct/secret/x"} {
		if got := logPath(secret, ""); !strings.HasSuffix(got, "/direct/***") {
			t.Fatalf("token logged: %s", got)
		}
	}
	anon.expect(anon.do("GET", strings.Replace(p, "/remote.php/", "/files/", 1), nil), 200)
	e.expect(e.do("DELETE", davRoot+"/v.mp4", nil), 204)
	anon.expect(anon.do("GET", p, nil), 404)
}
