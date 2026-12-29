package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"ncclone/internal/config"
	"ncclone/internal/dbtest"
	"ncclone/internal/users"
)

// appSearch is the body the Android library's NcSearchMethod builds, with a shortened select.
func appSearch(scope, where, order string, limit int) string {
	body := `<?xml version="1.0" encoding="UTF-8"?><d:searchrequest xmlns:d="DAV:" xmlns:oc="http://nextcloud.com/ns"><d:basicsearch>` +
		`<d:select><d:prop><d:getcontenttype/><oc:fileid xmlns:oc="http://owncloud.org/ns"/><oc:favorite xmlns:oc="http://owncloud.org/ns"/>` +
		`<nc:has-preview xmlns:nc="http://owncloud.org/ns"/></d:prop></d:select>` +
		`<d:from><d:scope><d:href>` + scope + `</d:href><d:depth>infinity</d:depth></d:scope></d:from>` +
		`<d:where>` + where + `</d:where><d:orderby>` + order + `</d:orderby>`
	if limit > 0 {
		body += `<d:limit><d:nresults>` + strconv.Itoa(limit) + `</d:nresults></d:limit>`
	}
	return body + `</d:basicsearch></d:searchrequest>`
}

func cond(op, prop, literal string) string {
	return "<d:" + op + "><d:prop><" + prop + "/></d:prop><d:literal>" + literal + "</d:literal></d:" + op + ">"
}

func TestAppSearch(t *testing.T) {
	ctx := context.Background()
	t.Setenv("NCCLONE_ADMIN_USER", "admin")
	t.Setenv("NCCLONE_ADMIN_PASSWORD", "correct-horse-battery")
	d, dir := dbtest.Open(t), t.TempDir()
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	ap, err := newServer(ctx, &config.Config{BaseURL: srv.URL, DataDir: dir}, d)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	h = ap.handler
	if _, err := (&users.Service{DB: d, Files: ap.files}).Create(ctx, "bob", "", "", "bob-password-1", false); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, url: srv.URL, user: "admin", pass: "correct-horse-battery", dataDir: dir}
	bob := &env{t: t, url: srv.URL, user: "bob", pass: "bob-password-1"}

	// root PROPFIND and OPTIONS, with and without the slash and under the alias
	for _, p := range []string{"/remote.php/dav", "/remote.php/dav/", "/files/dav/"} {
		base := "/remote.php/dav/"
		if strings.HasPrefix(p, "/files/") {
			base = "/files/dav/"
		}
		got := e.expect(e.do("PROPFIND", p, nil, "Depth", "infinity"), 207)
		for _, want := range []string{"<d:href>" + base + "</d:href>", base + "files/<", base + "uploads/<", base + "trashbin/<", base + "versions/<",
			"<d:current-user-principal><d:href>" + base + "principals/users/admin/</d:href>"} {
			if !strings.Contains(got, want) {
				t.Fatalf("%s: no %q in %s", p, want, got)
			}
		}
		if got := e.expect(e.do("PROPFIND", p, nil, "Depth", "0"), 207); strings.Count(got, "<d:response>") != 1 {
			t.Fatalf("depth 0: %s", got)
		}
		res := e.do("OPTIONS", p, nil)
		e.expect(res, 200)
		if !strings.Contains(res.Header.Get("Allow"), "SEARCH") {
			t.Fatalf("Allow: %q", res.Header.Get("Allow"))
		}
	}
	anon := &env{t: t, url: srv.URL}
	anon.expect(anon.do("SEARCH", "/remote.php/dav", nil), 401)

	old := time.Now().Add(-30 * 24 * time.Hour).Unix()
	now := time.Now().Unix()
	put := func(name string, mtime int64) {
		t.Helper()
		e.expect(e.do("PUT", davRoot+"/"+name, strings.NewReader("x"), "X-OC-Mtime", strconv.FormatInt(mtime, 10)), 201)
	}
	e.expect(e.do("MKCOL", davRoot+"/Holiday%20pics", nil), 201)
	put("Holiday%20pics/beach.png", now-100)
	put("old.jpg", old)
	put("clip.mp4", now-50)
	put("notes-beach.txt", now-10)
	id := regexp.MustCompile(`<oc:fileid>(\d+)<`).FindStringSubmatch(e.propfind("/old.jpg", "0"))[1]
	e.expect(e.do("PROPPATCH", davRoot+"/old.jpg", strings.NewReader(`<d:propertyupdate xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">`+
		`<d:set><d:prop><oc:favorite>1</oc:favorite></d:prop></d:set></d:propertyupdate>`)), 207)

	hrefs := regexp.MustCompile(`<d:href>/remote.php/dav/files/admin/([^<]*)</d:href>`)
	search := func(who *env, body string) string {
		t.Helper()
		return who.expect(who.do("SEARCH", "/remote.php/dav", strings.NewReader(body), "Content-Type", "text/xml"), 207)
	}
	check := func(where, order string, limit int, want ...string) {
		t.Helper()
		got := search(e, appSearch("/files/admin", where, order, limit))
		var names []string
		for _, m := range hrefs.FindAllStringSubmatch(got, -1) {
			names = append(names, m[1])
		}
		if strings.Join(names, " ") != strings.Join(want, " ") {
			t.Fatalf("%s: got %q want %q\n%s", where, names, want, got)
		}
	}
	const newest = `<d:order><d:prop><d:getlastmodified/></d:prop><d:descending/></d:order>`
	name := cond("like", "d:displayname", "%BEACH%")
	check(name, "", 0, "notes-beach.txt", "Holiday%20pics/beach.png")
	check(name, "", 1, "notes-beach.txt")
	check("<d:and><d:is-collection/>"+cond("like", "d:displayname", "%holiday%")+"</d:and>", "", 0, "Holiday%20pics/")
	image, video := cond("like", "d:getcontenttype", "image/%"), cond("like", "d:getcontenttype", "video/%")
	check(image, newest, 0, "Holiday%20pics/beach.png", "old.jpg")
	media := "<d:or>" + image + video + "</d:or>"
	check(media, newest, 0, "clip.mp4", "Holiday%20pics/beach.png", "old.jpg")
	gallery := "<d:and>" + cond("lt", "d:getlastmodified", strconv.FormatInt(now-50, 10)) + cond("gt", "d:getlastmodified", "0") + media + "</d:and>"
	check(gallery, newest, 150, "Holiday%20pics/beach.png", "old.jpg")
	week := cond("gt", "d:getlastmodified", time.Now().UTC().Add(-7*24*time.Hour).Format("2006-01-02T15:04:05Z"))
	check("<d:and>"+cond("lt", "d:getlastmodified", strconv.FormatInt(now-20, 10))+week+"</d:and>", newest, 0, "clip.mp4", "Holiday%20pics/beach.png")
	check(cond("eq", "oc:favorite", "yes"), "", 0, "old.jpg")
	check(cond("eq", "oc:fileid", id), "", 0, "old.jpg")
	got := search(e, appSearch("/files/admin/Holiday pics", image, "", 0))
	if len(hrefs.FindAllString(got, -1)) != 1 || !strings.Contains(got, "<nc:has-preview>true</nc:has-preview>") ||
		!strings.Contains(got, "<d:getcontenttype>image/png</d:getcontenttype>") {
		t.Fatalf("folder scope: %s", got)
	}
	if got := e.expect(e.do("SEARCH", "/files/dav/", strings.NewReader(appSearch("/files/admin", name, "", 0))), 207); !strings.Contains(got, "<d:href>/files/dav/files/admin/notes-beach.txt<") {
		t.Fatalf("alias: %s", got)
	}

	// another user's files: refused as a scope, and never part of an answer
	bob.expect(bob.do("SEARCH", "/remote.php/dav/", strings.NewReader(appSearch("/files/admin", name, "", 0))), 403)
	for _, where := range []string{name, media, cond("eq", "oc:favorite", "yes"), cond("eq", "oc:fileid", id)} {
		if got := search(bob, appSearch("/files/bob", where, "", 0)); strings.Contains(got, "<d:response>") {
			t.Fatalf("%s: bob got %s", where, got)
		}
	}

	// not understood: 400
	for _, where := range []string{
		"", "<d:like><d:prop/><d:literal>x</d:literal></d:like>", // what the app sends for "recently added"
		cond("like", "d:displayname", "beach"), cond("eq", "oc:owner-id", "admin"), "<d:or>" + cond("eq", "oc:favorite", "yes") + image + "</d:or>",
		"<d:and/>", "<d:not>" + image + "</d:not>",
	} {
		e.expect(e.do("SEARCH", "/remote.php/dav/", strings.NewReader(appSearch("/files/admin", where, "", 0))), 400)
	}
	e.expect(e.do("SEARCH", "/remote.php/dav/", strings.NewReader("not xml")), 400)
}
