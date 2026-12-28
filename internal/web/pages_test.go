package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

func form(kv ...string) *strings.Reader {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return strings.NewReader(v.Encode())
}

func TestBuildFooterRequiresAdmin(t *testing.T) {
	e := browserServer(t, "")
	e.web.Version, e.web.Commit, e.web.BuildDate = "v1.2.3", "abcde42", "2026-12-23T12:34:56Z"
	for _, path := range []string{"/login", "/s/bad-link", "/", "/account"} {
		body := e.request("GET", path, nil, path == "/" || path == "/account").Body.String()
		for _, private := range []string{`<footer class="build-meta">`, e.web.Version, e.web.Commit, e.web.BuildDate} {
			if strings.Contains(body, private) {
				t.Errorf("%s exposed build information to a non-admin", path)
			}
		}
	}
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE users SET is_admin = TRUE WHERE id = ?`, e.user.ID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/admin?tab=mounts", "/account"} {
		body := e.request("GET", path, nil, true).Body.String()
		if !strings.Contains(body, "Version v1.2.3 · Commit abcde42 · Built 2026-12-23T12:34:56Z") {
			t.Errorf("%s missing admin build info", path)
		}
	}
}

func TestPagesRequireLoginAndAdminRole(t *testing.T) {
	e := browserServer(t, "")
	for _, p := range []string{"/shares", "/trash", "/versions?path=a", "/admin"} {
		if w := e.request("GET", p, nil, false); w.Code != http.StatusSeeOther {
			t.Fatalf("anonymous GET %s: %d", p, w.Code)
		}
	}
	if w := e.request("GET", "/admin", nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin GET /admin: %d", w.Code)
	}
	for _, p := range []string{"/admin/users", "/admin/groups", "/admin/mounts"} {
		if w := e.request("POST", p, form("username", "x", "name", "g"), true); w.Code != http.StatusForbidden {
			t.Fatalf("non-admin POST %s: %d", p, w.Code)
		}
	}
	// A cross-site POST with a valid session is refused.
	r := httptest.NewRequest("POST", "http://example.test/shares", form("path", "x", "type", "link"))
	r.AddCookie(e.cookie)
	r.Header.Set("Origin", "http://evil.test")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin share create: %d", w.Code)
	}
}

func TestShareLinkLifecycleOnWeb(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.web.FS.Mkdir(ctx, e.user, "pub"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.web.FS.Put(ctx, e.user, "pub/a.txt", strings.NewReader("hi"), 2, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	created := e.request("POST", "/shares", form("path", "pub", "type", "link", "password", "sesame-pass"), true)
	if created.Code != http.StatusOK || !strings.Contains(created.Body.String(), "Link created") {
		t.Fatalf("create: %d %s", created.Code, created.Body)
	}
	m := regexp.MustCompile(`/s/[0-9a-f]+`).FindString(created.Body.String())
	page := e.request("GET", "/shares", nil, true).Body.String()
	if m == "" || !strings.Contains(page, "(password)") {
		t.Fatalf("link missing from page: %s", page)
	}
	if strings.Contains(page, "/s/") {
		t.Fatalf("the share list shows a link token again: %s", page)
	}
	if w := e.request("GET", m, nil, false); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Password required") {
		t.Fatalf("anonymous link must ask for the password: %d", w.Code)
	}
	if w := e.request("POST", m, form("password", "wrong"), false); w.Code != http.StatusForbidden {
		t.Fatalf("wrong password: %d", w.Code)
	}
	w := e.request("POST", m, form("password", "sesame-pass"), false)
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) == 0 {
		t.Fatalf("right password: %d", w.Code)
	}
	r := httptest.NewRequest("GET", "http://example.test"+m, nil)
	r.AddCookie(w.Result().Cookies()[0])
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	if !strings.Contains(rec.Body.String(), "a.txt") || !strings.Contains(rec.Body.String(), m+"/a.txt") {
		t.Fatalf("listing after unlock: %s", rec.Body)
	}
	id := regexp.MustCompile(`/shares/(\d+)/delete`).FindStringSubmatch(page)[1]
	if w := e.request("POST", "/shares/"+id+"/delete", nil, true); w.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := e.request("GET", m, nil, false); !strings.Contains(w.Body.String(), "not found") && !strings.Contains(w.Body.String(), "Link not found") {
		t.Fatalf("deleted link still served: %s", w.Body)
	}
}

// Each password link has its own cookie: unlocking a second one must not lock the first again.
func TestSeveralPasswordLinksStayUnlocked(t *testing.T) {
	e := browserServer(t, "/cloud")
	ctx := context.Background()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	visit := func(method, p string, body io.Reader) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://example.test"+p, body)
		for _, c := range jar.Cookies(r.URL) {
			r.AddCookie(c)
		}
		if method == "POST" {
			r.Header.Set("Origin", "http://example.test")
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		jar.SetCookies(r.URL, w.Result().Cookies())
		return w
	}
	var links []string
	for _, dir := range []string{"one", "two", "three"} {
		if _, err := e.web.FS.Mkdir(ctx, e.user, dir); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.web.FS.Put(ctx, e.user, dir+"/a.txt", strings.NewReader("in "+dir), int64(len("in "+dir)), 0, "", vfsNoCond); err != nil {
			t.Fatal(err)
		}
		created := e.request("POST", "/cloud/shares", form("path", dir, "type", "link", "password", "sesame-pass"), true)
		link := regexp.MustCompile(`/cloud/s/[0-9a-f]+`).FindString(created.Body.String())
		if link == "" {
			t.Fatalf("create: %d %s", created.Code, created.Body)
		}
		links = append(links, link)
	}
	for _, link := range links[:2] {
		if w := visit("POST", link, form("password", "sesame-pass")); w.Code != http.StatusSeeOther {
			t.Fatalf("unlock: %d %s", w.Code, w.Body)
		}
	}
	for i, dir := range []string{"one", "two"} {
		if w := visit("GET", links[i], nil); !strings.Contains(w.Body.String(), links[i]+"/a.txt") {
			t.Fatalf("%s asks again: %s", dir, w.Body)
		}
		if w := visit("GET", links[i]+"/a.txt", nil); w.Body.String() != "in "+dir {
			t.Fatalf("download from %s: %d %s", dir, w.Code, w.Body)
		}
	}
	for _, p := range []string{links[2], links[2] + "/a.txt"} {
		if w := visit("GET", p, nil); !strings.Contains(w.Body.String(), "Password required") {
			t.Fatalf("locked link served: %s", w.Body)
		}
	}
}

// A build is shared by everyone who asks for the image, so it must not end when the first visitor leaves.
func TestThumbnailBuildOutlivesFirstVisitor(t *testing.T) {
	e := browserServer(t, "")
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 200, 100))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.web.FS.Put(context.Background(), e.user, "pic.png", &img, int64(img.Len()), 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	held := 0
	release := func() {
		for ; held > 0; held-- {
			<-readSlots
		}
	}
	defer release()
	for ; held < cap(readSlots); held++ {
		readSlots <- struct{}{}
	}
	// waitFor blocks until one goroutine's stack holds all the parts; singleflight has no hook to wait on.
	waitFor := func(parts ...string) {
		t.Helper()
		buf := make([]byte, 1<<20)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		next:
			for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
				for _, p := range parts {
					if !strings.Contains(g, p) {
						continue next
					}
				}
				return
			}
		}
		t.Fatalf("no goroutine reached %v", parts)
	}
	get := func(ctx context.Context) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			r := httptest.NewRequest("GET", "http://example.test/thumb?path=pic.png", nil).WithContext(ctx)
			r.AddCookie(e.cookie)
			w := httptest.NewRecorder()
			e.h.ServeHTTP(w, r)
			done <- w
		}()
		return done
	}
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	first := get(ctx)
	waitFor(" [select", ").makeThumb")
	second := get(context.Background())
	waitFor("sync.(*WaitGroup).Wait", "singleflight.(*Group).Do(")
	leave() // wakes a build that listens to the first request before the slots are free
	release()
	<-first
	w := <-second
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("second visitor: %d %s", w.Code, w.Body)
	}
	if _, err := jpeg.Decode(w.Body); err != nil {
		t.Fatal(err)
	}
}

func TestTrashAndVersionsPages(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	put := func(body string) {
		if _, _, err := e.web.FS.Put(ctx, e.user, "doc.txt", strings.NewReader(body), int64(len(body)), 0, "", vfsNoCond); err != nil {
			t.Fatal(err)
		}
	}
	put("one")
	put("two!")
	vp := e.request("GET", "/versions?path=doc.txt", nil, true).Body.String()
	m := regexp.MustCompile(`name="version" value="(\d+)"`).FindStringSubmatch(vp)
	if m == nil {
		t.Fatalf("no version listed after overwrite: %s", vp)
	}
	if w := e.request("POST", "/versions/restore", form("path", "doc.txt", "version", m[1]), true); w.Code != http.StatusSeeOther {
		t.Fatalf("restore version: %d", w.Code)
	}
	if w := e.request("GET", "/versions?path=nope.txt", nil, true); w.Code != http.StatusNotFound {
		t.Fatalf("versions of missing file: %d", w.Code)
	}
	if err := e.web.FS.Delete(ctx, e.user, "doc.txt", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	tp := e.request("GET", "/trash", nil, true).Body.String()
	tm := regexp.MustCompile(`/trash/(\d+)/restore`).FindStringSubmatch(tp)
	if tm == nil || !strings.Contains(tp, "doc.txt") {
		t.Fatalf("deleted file not in trash: %s", tp)
	}
	if w := e.request("POST", "/trash/"+tm[1]+"/restore", nil, true); w.Code != http.StatusSeeOther {
		t.Fatalf("restore: %d", w.Code)
	}
	if _, err := e.web.FS.Stat(ctx, e.user, "doc.txt"); err != nil {
		t.Fatalf("file not back after restore: %v", err)
	}
}

func TestLoginThrottleIsPerUsername(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.users.Create(ctx, "bob", "Bob", "", "bobs-long-password", false); err != nil {
		t.Fatal(err)
	}
	try := func(user, pass string) error {
		r := httptest.NewRequest("GET", "http://example.test/", nil).WithContext(ctx)
		r.RemoteAddr = "192.0.2.7:1234" // same client IP for everyone: a NAT
		r.SetBasicAuth(user, pass)
		_, err := e.web.Auth.Authenticate(r)
		return err
	}
	for i := 0; i < 30; i++ {
		try("alice", "wrong-password")
	}
	if err := try("alice", "wrong-password"); err == nil || err.Error() != "too many failed logins" {
		t.Fatalf("alice not throttled: %v", err)
	}
	if err := try("bob", "bobs-long-password"); err != nil {
		t.Fatalf("bob locked out by alice's failures on the same IP: %v", err)
	}
}

func TestHomeSkipsUnavailableMountAndOffersAdminRecovery(t *testing.T) {
	e := browserServer(t, "/cloud")
	ctx := t.Context()
	root := t.TempDir()
	mount := filepath.Join(root, "Photos")
	for _, name := range []string{"Photos", "Music"} {
		if err := e.web.FS.AddMount(ctx, name, filepath.Join(root, name), "all", "", false, false); err != nil {
			t.Fatal(err)
		}
	}
	entry, _, err := e.web.FS.Put(ctx, e.user, "Photos/picture.jpg", strings.NewReader("abc"), 3, 0, "", vfsNoCond)
	if err != nil {
		t.Fatal(err)
	}
	// The folder is indexed but its disk is absent when the server reopens it.
	e.files.Close()
	if err := os.Rename(mount, filepath.Join(root, "detached")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(mount, 0o750); err != nil {
		t.Fatal(err)
	}
	action := fmt.Sprintf("/cloud/admin/storages/%d/accept-empty", entry.Entry.StorageID)
	get := func() string {
		t.Helper()
		w := e.request("GET", "/cloud/", nil, true)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="/cloud/?dir=Music"`) {
			t.Fatalf("healthy mount not accessible: %d", w.Code)
		}
		return w.Body.String()
	}
	body := get()
	if strings.Contains(body, mount) || strings.Contains(body, action) || strings.Contains(body, `href="/cloud/?dir=Photos"`) ||
		strings.Count(body, "Folder mount Photos") != 1 {
		t.Fatal("expected one private warning in place of the unavailable mount")
	}
	if w := e.request("POST", action, form(), true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin could accept storage: %d", w.Code)
	}
	if _, err := e.files.DB.Exec(ctx, `UPDATE users SET is_admin = TRUE WHERE id = ?`, e.user.ID); err != nil {
		t.Fatal(err)
	}
	body = get()
	if !strings.Contains(body, mount) || strings.Count(body, `action="`+action+`"`) != 1 || !strings.Contains(body, "data-confirm=") {
		t.Fatal("missing admin warning, confirmation or recovery action")
	}
	if w := e.request("POST", action, form(), true); w.Code != http.StatusSeeOther {
		t.Fatalf("admin accept: %d", w.Code)
	}
	if body = get(); strings.Contains(body, "Folder mount Photos") || !strings.Contains(body, `href="/cloud/?dir=Photos"`) {
		t.Fatal("mount was not restored after explicit acceptance")
	}
}

func TestAdminHappyPaths(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", true, false, -1); err != nil { // make the session user an admin
		t.Fatal(err)
	}
	post := func(path string, kv ...string) int { return e.request("POST", path, form(kv...), true).Code }
	if c := post("/admin/users", "username", "carol", "password", "carols-long-password"); c != http.StatusSeeOther {
		t.Fatalf("create user: %d", c)
	}
	if c := post("/admin/users", "username", "dave", "password", "short"); c != http.StatusBadRequest {
		t.Fatalf("weak password accepted: %d", c)
	}
	if c := post("/admin/groups", "name", "staff"); c != http.StatusSeeOther {
		t.Fatalf("create group: %d", c)
	}
	dir := t.TempDir()
	if c := post("/admin/mounts", "point", "Team", "root", dir, "scope", "group", "scope_name", "staff"); c != http.StatusSeeOther {
		t.Fatalf("add mount: %d", c)
	}
	if c := post("/admin/mounts", "point", "Bad", "root", "relative/path", "scope", "all"); c != http.StatusBadRequest {
		t.Fatalf("relative mount root accepted: %d", c)
	}
	// Saving a user with an empty quota field must mean unlimited, not zero bytes.
	if c := post("/admin/users/"+strconv.FormatInt(e.user.ID, 10), "display_name", "Alice", "admin", "on", "quota_gb", ""); c != http.StatusSeeOther {
		t.Fatalf("update user: %d", c)
	}
	if u, _ := e.users.ByID(ctx, e.user.ID); u.Quota != -1 {
		t.Fatalf("empty quota saved as %d, want -1 (unlimited)", u.Quota)
	}
	tab := func(name string) string { return e.request("GET", "/admin?tab="+name, nil, true).Body.String() }
	page := tab("users") + tab("groups") + tab("mounts")
	for _, want := range []string{"carol", "staff", "Team"} {
		if !strings.Contains(page, want) {
			t.Fatalf("admin page lacks %q", want)
		}
	}
	m := regexp.MustCompile(`/admin/mounts/(\d+)/delete`).FindStringSubmatch(page)
	if m == nil || post("/admin/mounts/"+m[1]+"/delete") != http.StatusSeeOther {
		t.Fatal("unmount failed")
	}
	dir2 := t.TempDir()
	// Mount edit: move the mount, make it read-only, open it to everyone.
	if c := post("/admin/mounts", "point", "Edit", "root", dir, "scope", "group", "scope_name", "staff"); c != http.StatusSeeOther {
		t.Fatalf("add mount: %d", c)
	}
	page = tab("mounts")
	mid := regexp.MustCompile(`/admin/mounts/(\d+)/delete`).FindStringSubmatch(page)[1]
	for _, want := range []string{`?tab=mounts" aria-current="page"`, `id="mount-edit-` + mid + `"`, `form="mount-edit-` + mid + `"`, `action="/admin/mounts/` + mid + `/rescan"`} {
		if !strings.Contains(page, want) {
			t.Errorf("mount controls missing %s", want)
		}
	}
	if c := post("/admin/mounts/"+mid, "point", "Moved", "path", dir2, "scope", "all", "read_only", "on"); c != http.StatusSeeOther {
		t.Fatalf("edit mount: %d", c)
	}
	if ms, _ := e.web.FS.Mounts(ctx); len(ms) != 1 || ms[0].Point != "Moved" || ms[0].ScopeKind() != "all" || !ms[0].ReadOnly || ms[0].Path != filepath.Clean(dir2) {
		t.Fatalf("mount after edit: %+v", ms)
	}
	if c := post("/admin/mounts/"+mid, "point", "Moved", "path", "relative/dir", "scope", "all"); c != http.StatusBadRequest {
		t.Fatalf("relative path accepted: %d", c)
	}
	if c := post("/admin/mounts/"+mid, "point", "Moved", "path", dir2, "scope", "group", "scope_name", "nope"); c != http.StatusBadRequest {
		t.Fatalf("edit to unknown group: %d", c)
	}
	// Rescan: a file dropped on disk shows up after the button, and the page reports the folder count.
	if err := os.MkdirAll(filepath.Join(dir2, "deep"), 0o750); err != nil {
		t.Fatal(err)
	}
	w := e.request("POST", "/admin/mounts/"+mid+"/rescan", form(), true)
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "scanned=2") {
		t.Fatalf("rescan: %d %q", w.Code, w.Header().Get("Location"))
	}
	if !strings.Contains(e.request("GET", "/admin?tab=mounts&scanned=2", nil, true).Body.String(), "Rescan finished: 2 folders read") {
		t.Fatal("rescan result not shown")
	}
	if c := post("/admin/mounts/rescan"); c != http.StatusSeeOther {
		t.Fatalf("rescan all: %d", c)
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(e.request("GET", "/admin?tab=mounts", nil, true).Body.String(), "Finished, folders read:"); {
		if time.Now().After(deadline) {
			t.Fatal("background rescan did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	post("/admin/mounts/" + mid + "/delete")
	if w := e.request("POST", "/admin/mounts", strings.NewReader("point=Scan&root="+url.QueryEscape(dir2)+"&scope=all&scan=on"), true); !strings.Contains(w.Header().Get("Location"), "scanned=2") {
		t.Fatalf("scan on add: %d %q", w.Code, w.Header().Get("Location"))
	}
	// OIDC settings: save, keep secret on edit, appear on login page, delete.
	oidcForm := []string{"id", "corp", "name", "Corp SSO", "issuer_url", "https://idp.example.test", "client_id", "ncc", "client_secret", "s3cret"}
	if c := post("/admin/oidc", oidcForm...); c != http.StatusSeeOther {
		t.Fatalf("save oidc: %d", c)
	}
	if c := post("/admin/oidc", "id", "bad", "issuer_url", "http://idp.example.test", "client_id", "x"); c != http.StatusBadRequest {
		t.Fatalf("plain-http issuer accepted: %d", c)
	}
	if c := post("/admin/oidc", "id", "corp", "name", "Renamed", "issuer_url", "https://idp.example.test", "client_id", "ncc"); c != http.StatusSeeOther {
		t.Fatalf("edit oidc: %d", c)
	}
	if ps, _ := e.users.OIDCProviders(ctx); len(ps) != 1 || ps[0].ClientSecret != "s3cret" || ps[0].Name != "Renamed" {
		t.Fatalf("oidc after edit: %+v", ps)
	}
	if body := tab("sso"); strings.Contains(body, "s3cret") {
		t.Fatal("client secret leaked into admin page")
	}
	if e.web.oidcByID("corp") == nil || len(e.web.oidcConfigs()) != 1 {
		t.Fatal("saved provider not active")
	}
	if c := post("/admin/oidc/corp/delete"); c != http.StatusSeeOther || e.web.oidcByID("corp") != nil {
		t.Fatalf("delete oidc: %d", c)
	}
	carol, _ := e.users.ByName(ctx, "carol")
	if _, err := e.users.NewAppPassword(ctx, carol.ID, "phone"); err != nil {
		t.Fatal(err)
	}
	page = tab("users")
	if !strings.Contains(page, `data-confirm="Delete user carol?`) {
		t.Fatal("user deletion has no confirmation")
	}
	ap := regexp.MustCompile(`/admin/apppasswords/(\d+)/revoke`).FindStringSubmatch(page)
	if ap == nil || post("/admin/apppasswords/"+ap[1]+"/revoke") != http.StatusSeeOther {
		t.Fatal("revoke app password failed")
	}
	gid := regexp.MustCompile(`/admin/groups/(\d+)/delete`).FindStringSubmatch(tab("groups"))[1]
	if c := post("/admin/groups/"+gid, "name", "crew"); c != http.StatusSeeOther {
		t.Fatalf("rename group: %d", c)
	}
	if c := post("/admin/users/" + strconv.FormatInt(e.user.ID, 10) + "/delete"); c != http.StatusBadRequest {
		t.Fatalf("self-delete allowed: %d", c)
	}
	if c := post("/admin/users/" + strconv.FormatInt(carol.ID, 10) + "/delete"); c != http.StatusSeeOther {
		t.Fatalf("delete user: %d", c)
	}
	if _, err := e.users.ByID(ctx, carol.ID); err == nil {
		t.Fatal("user not deleted")
	}
}

func TestSharesAndTrashAreOwnerScoped(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	bob, err := e.users.Create(ctx, "bob", "", "", "bobs-long-password", false)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := e.web.Auth.StartSession(rec, httptest.NewRequest("GET", "http://example.test/", nil), bob); err != nil {
		t.Fatal(err)
	}
	bobCookie := rec.Result().Cookies()[0]
	asBob := func(method, p string, body *strings.Reader) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://example.test"+p, body)
		r.AddCookie(bobCookie)
		if method == "POST" {
			r.Header.Set("Origin", "http://example.test")
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = e.web.FS.Mkdir(ctx, e.user, "pub")
	must(err)
	_, _, err = e.web.FS.Put(ctx, e.user, "pub/a.txt", strings.NewReader("hi"), 2, 0, "", vfsNoCond)
	must(err)
	_, _, err = e.web.FS.Put(ctx, e.user, "gone.txt", strings.NewReader("x"), 1, 0, "", vfsNoCond)
	must(err)

	// Create: bad input is rejected with the right status; a user share shows up in the recipient's tree.
	for _, c := range []struct {
		want int
		kv   []string
	}{
		{http.StatusBadRequest, []string{"path", "pub", "type", "link", "expires", "not-a-date"}},
		{http.StatusNotFound, []string{"path", "nope", "type", "link"}},
		{http.StatusBadRequest, []string{"path", "pub", "type", "user", "recipient", "nobody"}},
		{http.StatusBadRequest, []string{"path", "pub", "type", "user", "recipient", "alice"}},
		{http.StatusBadRequest, []string{"path", "pub", "type", "link", "expires", "2000-01-01"}},
	} {
		if w := e.request("POST", "/shares", form(c.kv...), true); w.Code != c.want {
			t.Errorf("create %v: got %d want %d", c.kv, w.Code, c.want)
		}
	}
	r := httptest.NewRequest("POST", "http://example.test/shares", form("path", "pub", "type", "link"))
	r.AddCookie(e.cookie)
	r.Header.Set("Origin", "http://evil.test")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if w := httptest.NewRecorder(); func() int { e.h.ServeHTTP(w, r); return w.Code }() != http.StatusForbidden {
		t.Error("cross-origin share create accepted")
	}
	if w := e.request("POST", "/shares", form("path", "pub", "type", "user", "recipient", "bob"), true); w.Code != http.StatusSeeOther {
		t.Fatalf("user share: %d %s", w.Code, w.Body)
	}
	if w := asBob("GET", "/", form()); !strings.Contains(w.Body.String(), "pub") {
		t.Fatalf("bob does not see the share: %s", w.Body)
	}

	// Bob cannot delete alice's share; it stays.
	page := e.request("GET", "/shares", nil, true).Body.String()
	id := regexp.MustCompile(`/shares/(\d+)/delete`).FindStringSubmatch(page)[1]
	asBob("POST", "/shares/"+id+"/delete", form())
	if !strings.Contains(e.request("GET", "/shares", nil, true).Body.String(), "/shares/"+id+"/delete") {
		t.Fatal("bob deleted alice's share")
	}

	// Bob cannot restore alice's trash entry.
	must(e.web.FS.Delete(ctx, e.user, "gone.txt", vfsNoCond))
	tid := regexp.MustCompile(`/trash/(\d+)/restore`).FindStringSubmatch(e.request("GET", "/trash", nil, true).Body.String())[1]
	asBob("POST", "/trash/"+tid+"/restore", form())
	if _, err := e.web.FS.Stat(ctx, bob, "gone.txt"); err == nil {
		t.Fatal("bob restored alice's trash into his tree")
	}
	if _, err := e.web.FS.Stat(ctx, e.user, "gone.txt"); err == nil {
		t.Fatal("bob restored alice's trash entry")
	}

	// With delete rights bob deletes in alice's folder, but only she can delete it for good, and the page says so.
	_, _, err = e.web.FS.Put(ctx, e.user, "pub/b.txt", strings.NewReader("x"), 1, 0, "", vfsNoCond)
	must(err)
	sid, _ := strconv.ParseInt(id, 10, 64)
	must(e.web.FS.UpdateSharePermissions(ctx, e.user, sid, vfs.Read|vfs.Delete))
	must(e.web.FS.Delete(ctx, bob, "pub/b.txt", vfsNoCond))
	const why = `disabled title="It came from someone else's folder: only its owner can delete it permanently."`
	if p := asBob("GET", "/trash", form()).Body.String(); !strings.Contains(p, why) {
		t.Fatalf("bob's trash page does not explain the refusal: %s", p)
	}
	if w := asBob("POST", "/trash/empty", form()); !strings.Contains(w.Header().Get("Location"), "except+for+items") {
		t.Fatalf("empty trash: %s", w.Header().Get("Location"))
	}
	if p := e.request("GET", "/trash", nil, true).Body.String(); !strings.Contains(p, "pub/b.txt") || strings.Contains(p, why) {
		t.Fatalf("alice's trash page: %s", p)
	}

	// Public link: subfolder files download, traversal and unknown tokens do not.
	tok := regexp.MustCompile(`/s/[0-9a-f]+`).FindString(e.request("POST", "/shares", form("path", "pub", "type", "link"), true).Body.String())
	if w := e.request("GET", tok+"/a.txt", nil, false); w.Code != http.StatusOK || w.Body.String() != "hi" {
		t.Fatalf("link file download: %d %q", w.Code, w.Body)
	}
	if w := e.request("GET", tok+"/..%2f..%2fgone.txt", nil, false); w.Code == http.StatusOK {
		t.Fatalf("link traversal served a file: %q", w.Body)
	}
	if w := e.request("GET", tok+"/missing.txt", nil, false); w.Code != http.StatusNotFound {
		t.Fatalf("missing file in link: %d", w.Code)
	}
}

func TestAccountPasswordAndQuotaBar(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, _, err := e.web.FS.Put(ctx, e.user, "f.txt", strings.NewReader("x"), 1, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	if p := e.request("GET", "/", nil, true).Body.String(); !strings.Contains(p, "used") || !strings.Contains(p, "data-action=\"move\"") {
		t.Fatalf("home lacks usage or move button: %s", p)
	}
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", false, false, 1<<20); err != nil {
		t.Fatal(err)
	}
	if p := e.request("GET", "/account", nil, true).Body.String(); !strings.Contains(p, "<progress") || !strings.Contains(p, "1.0 MiB") {
		t.Fatalf("account page lacks quota bar: %s", p)
	}
	for _, c := range []struct {
		want int
		kv   []string
	}{
		{http.StatusBadRequest, []string{"current", "wrong", "new", "another-long-pass", "confirm", "another-long-pass"}},
		{http.StatusBadRequest, []string{"current", "browser-password", "new", "another-long-pass", "confirm", "different-long-pass"}},
		{http.StatusBadRequest, []string{"current", "browser-password", "new", "short", "confirm", "short"}},
		{http.StatusOK, []string{"current", "browser-password", "new", "another-long-pass", "confirm", "another-long-pass"}},
	} {
		if w := e.request("POST", "/account/password", form(c.kv...), true); w.Code != c.want {
			t.Errorf("password change %v: got %d want %d", c.kv, w.Code, c.want)
		}
	}
	if _, ok, _ := e.users.CheckPassword(ctx, "alice", "another-long-pass"); !ok {
		t.Fatal("new password not active")
	}
	if w := e.request("GET", "/account", nil, false); w.Code != http.StatusSeeOther {
		t.Fatalf("anonymous /account: %d", w.Code)
	}
}

func TestTrashPurgeAndEmpty(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	for _, n := range []string{"a.txt", "b.txt"} {
		if _, _, err := e.web.FS.Put(ctx, e.user, n, strings.NewReader("x"), 1, 0, "", vfsNoCond); err != nil {
			t.Fatal(err)
		}
		if err := e.web.FS.Delete(ctx, e.user, n, vfsNoCond); err != nil {
			t.Fatal(err)
		}
	}
	ids := regexp.MustCompile(`/trash/(\d+)/purge`).FindAllStringSubmatch(e.request("GET", "/trash", nil, true).Body.String(), -1)
	if len(ids) != 2 {
		t.Fatalf("want 2 trash rows, got %d", len(ids))
	}
	if w := e.request("POST", "/trash/"+ids[0][1]+"/purge", form(), true); w.Code != http.StatusSeeOther {
		t.Fatalf("purge: %d", w.Code)
	}
	if items, _ := e.web.FS.TrashItems(ctx, e.user); len(items) != 1 {
		t.Fatalf("after purge: %d items", len(items))
	}
	if w := e.request("POST", "/trash/empty", form(), true); w.Code != http.StatusSeeOther {
		t.Fatalf("empty: %d", w.Code)
	}
	if items, _ := e.web.FS.TrashItems(ctx, e.user); len(items) != 0 {
		t.Fatalf("after empty: %d items", len(items))
	}
	if w := e.request("POST", "/trash/empty", form(), false); w.Code != http.StatusForbidden {
		t.Fatalf("anonymous empty: %d", w.Code)
	}
}

func TestAccountAppPasswords(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	mine, err := e.users.NewAppPassword(ctx, e.user.ID, "my phone")
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.users.Create(ctx, "mallory", "", "", "mallory-password", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.users.NewAppPassword(ctx, other.ID, "her laptop"); err != nil {
		t.Fatal(err)
	}
	page := e.request("GET", "/account?tab=apps", nil, true).Body.String()
	if !strings.Contains(page, "my phone") || strings.Contains(page, "her laptop") {
		t.Fatalf("account lists the wrong app passwords: %s", page)
	}
	ids := regexp.MustCompile(`/account/apppasswords/(\d+)/revoke`).FindAllStringSubmatch(page, -1)
	if len(ids) != 1 {
		t.Fatalf("want 1 revoke form, got %d", len(ids))
	}
	all, _ := e.users.AppPasswords(ctx)
	var hers int64
	for _, a := range all {
		if a.UserID == other.ID {
			hers = a.ID
		}
	}
	if w := e.request("POST", "/account/apppasswords/"+strconv.FormatInt(hers, 10)+"/revoke", form(), true); w.Code != http.StatusNotFound {
		t.Fatalf("revoking another user's token: %d", w.Code)
	}
	if w := e.request("POST", "/account/apppasswords/"+ids[0][1]+"/revoke", form(), true); w.Code != http.StatusSeeOther {
		t.Fatalf("revoke own: %d", w.Code)
	}
	if _, ok, _ := e.users.CheckAppPassword(ctx, "alice", mine); ok {
		t.Fatal("revoked token still works")
	}
}

func TestAccountCreatesOwnAppPassword(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	other, err := e.users.Create(ctx, "mallory", "", "", "mallory-password", false)
	if err != nil {
		t.Fatal(err)
	}
	field := regexp.MustCompile(`id="new-app-password" value="([0-9a-f]{72})"`)
	// Ids of another user in the request are ignored.
	otherID := strconv.FormatInt(other.ID, 10)
	w := e.request("POST", "/account/apppasswords", form("name", "  laptop  ", "id", otherID, "user_id", otherID, "username", "mallory"), true)
	m := field.FindStringSubmatch(w.Body.String())
	if w.Code != http.StatusOK || m == nil {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	tok := m[1]
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control: %q", w.Header().Get("Cache-Control"))
	}
	if strings.Count(w.Body.String(), tok) != 1 || !strings.Contains(w.Body.String(), `id="new-app-user" value="alice"`) ||
		!strings.Contains(w.Body.String(), "<td>laptop</td>") {
		t.Fatalf("created page: %s", w.Body)
	}
	if u, ok, _ := e.users.CheckAppPassword(ctx, "alice", tok); !ok || u.ID != e.user.ID {
		t.Fatal("shown token does not sign in as its creator")
	}
	if _, ok, _ := e.users.CheckAppPassword(ctx, "mallory", tok); ok {
		t.Fatal("token signs in as another user")
	}
	page := e.request("GET", "/account?tab=apps", nil, true).Body.String()
	if !strings.Contains(page, "<td>laptop</td>") || strings.Contains(page, tok) || field.MatchString(page) {
		t.Fatalf("later GET: %s", page)
	}

	// An empty name gets the default; a long one is cut to 200 bytes on a character boundary.
	for _, name := range []string{"  ", "a" + strings.Repeat("é", 150)} {
		if w := e.request("POST", "/account/apppasswords", form("name", name), true); w.Code != http.StatusOK {
			t.Fatalf("create %q: %d", name, w.Code)
		}
	}
	all, err := e.users.AppPasswords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, a := range all {
		if a.UserID != e.user.ID {
			t.Fatalf("app password made for user %d", a.UserID)
		}
		names[a.Name] = true
	}
	if len(all) != 3 || !names["gofileserver-sync"] || !names["a"+strings.Repeat("é", 99)] {
		t.Fatalf("names: %v", names)
	}

	if w := e.request("POST", "/account/apppasswords", form(), false); w.Code != http.StatusForbidden {
		t.Fatalf("no session: %d", w.Code)
	}
	r := httptest.NewRequest("POST", "http://example.test/account/apppasswords", form())
	r.AddCookie(e.cookie)
	r.Header.Set("Origin", "http://evil.test")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	foreign := httptest.NewRecorder()
	e.h.ServeHTTP(foreign, r)
	if foreign.Code != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", foreign.Code)
	}
	// The admin route that made one for any user is gone, also for administrators.
	if _, err := e.files.DB.Exec(ctx, `UPDATE users SET is_admin = TRUE WHERE id = ?`, e.user.ID); err != nil {
		t.Fatal(err)
	}
	if w := e.request("POST", "/admin/users/"+otherID+"/apppassword", form(), true); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("old admin route: %d", w.Code)
	}
	if all, _ := e.users.AppPasswords(ctx); len(all) != 3 {
		t.Fatalf("refused requests created app passwords: %d", len(all))
	}
}

func TestSharePermissionsEditAndRecipients(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.users.Create(ctx, "bobby", "Bobby Tables", "", "bobby-long-password", false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.web.FS.Mkdir(ctx, e.user, "pub"); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/shares/recipients?type=user&", nil, true); w.Body.String() != `[{"value":"bobby","label":"Bobby Tables (bobby)"}]`+"\n" {
		t.Fatalf("recipient list: %s", w.Body)
	}
	if _, err := e.users.CreateGroup(ctx, "staff"); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/shares/recipients?type=group", nil, true); w.Body.String() != `[{"value":"staff","label":"staff"}]`+"\n" {
		t.Fatalf("group list: %s", w.Body)
	}
	if w := e.request("GET", "/shares/recipients?type=user", nil, false); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "bobby") {
		t.Fatalf("anonymous recipient search leaked: %s", w.Body)
	}
	e.request("POST", "/shares", form("path", "pub", "type", "user", "recipient", "bobby"), true)
	e.request("POST", "/shares", form("path", "pub", "type", "link"), true)
	page := e.request("GET", "/shares", nil, true).Body.String()
	ids := regexp.MustCompile(`/shares/(\d+)/permissions`).FindAllStringSubmatch(page, -1)
	if len(ids) != 1 {
		t.Fatalf("want one editable share (links are read-only), got %d", len(ids))
	}
	if w := e.request("POST", "/shares/"+ids[0][1]+"/permissions", form("edit", "on", "create", "on"), true); w.Code != http.StatusSeeOther {
		t.Fatalf("edit permissions: %d %s", w.Code, w.Body)
	}
	if p := e.request("GET", "/shares", nil, true).Body.String(); !strings.Contains(p, "read, edit, create") {
		t.Fatalf("permissions not updated: %s", p)
	}
	if w := e.request("POST", "/shares/999999/permissions", form("edit", "on"), true); w.Code != http.StatusNotFound {
		t.Fatalf("unknown share: %d", w.Code)
	}
}

// Every request of a recipient resolves all shares they got, so one user cannot send thousands. Links do not count.
func TestShareLimitIsExplained(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	bob, err := e.users.Create(ctx, "bob", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := e.web.FS.Mkdir(ctx, e.user, "pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.files.DB.InTx(ctx, func(tx *db.Tx) error {
		for i := 0; i < 499; i++ {
			if _, err := tx.Exec(ctx, `INSERT INTO shares (owner_id, file_id, type, recipient_user_id, permissions, password_hash, expires_at, target_name)
				VALUES (?, ?, 'user', ?, 1, '', 0, 'pub')`, e.user.ID, dir.Entry.ID, bob.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	toBob := func() *httptest.ResponseRecorder {
		return e.request("POST", "/shares", form("path", "pub", "type", "user", "recipient", "bob"), true)
	}
	if w := toBob(); w.Code != http.StatusSeeOther {
		t.Fatalf("share 500: %d", w.Code)
	}
	if w := toBob(); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "you already have 500 shares with users and groups") {
		t.Fatalf("share 501: %d %s", w.Code, w.Body)
	}
	if w := e.request("POST", "/shares", form("path", "pub", "type", "link"), true); w.Code != http.StatusOK {
		t.Fatalf("link: %d", w.Code)
	}
}

func TestZipDownload(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := e.web.FS.Mkdir(ctx, e.user, "d")
	must(err)
	_, _, err = e.web.FS.Put(ctx, e.user, "d/in.txt", strings.NewReader("inner"), 5, 0, "", vfsNoCond)
	must(err)
	_, _, err = e.web.FS.Put(ctx, e.user, "top.txt", strings.NewReader("top"), 3, 0, "", vfsNoCond)
	must(err)
	w := e.request("GET", "/zip?n=d&n=top.txt", nil, true)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("zip: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	must(err)
	got := map[string]bool{}
	for _, f := range zr.File {
		got[f.Name] = true
	}
	if !got["d/in.txt"] || !got["top.txt"] || len(got) != 2 {
		t.Fatalf("zip entries: %v", got)
	}
	defer func(n int) { maxZipEntries = n }(maxZipEntries)
	maxZipEntries = 1
	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Errorf("zip over the limit: recovered %v, want an aborted response", p)
			}
		}()
		e.request("GET", "/zip?n=d&n=top.txt", nil, true)
	}()
	// An indexed file that cannot be opened aborts the download instead of being left out.
	maxZipEntries = 100
	must(os.Remove(filepath.Join(e.web.Files.DataDir, "home", "alice", "top.txt")))
	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Errorf("zip with an unreadable file: recovered %v, want an aborted response", p)
			}
		}()
		e.request("GET", "/zip?n=top.txt", nil, true)
	}()
	for _, bad := range []string{"/zip?n=..", "/zip?n=a/b", "/zip", "/zip?n=missing"} {
		if w := e.request("GET", bad, nil, true); w.Code == http.StatusOK {
			t.Errorf("%s accepted", bad)
		}
	}
	if w := e.request("GET", "/zip?n=top.txt", nil, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous zip: %d", w.Code)
	}
}

func TestSearchAcrossFolders(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.web.FS.Mkdir(ctx, e.user, "deep"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.web.FS.Put(ctx, e.user, "deep/Report-2026.txt", strings.NewReader("x"), 1, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	if p := e.request("GET", "/search?q=report", nil, true).Body.String(); !strings.Contains(p, "Report-2026.txt") || !strings.Contains(p, "Home/deep") {
		t.Fatalf("search missed a nested file: %s", p)
	}
	// The link that the Nextcloud apps get for this file.
	if w := e.request("GET", "/?dir=deep&q=Report-2026.txt&scrollto=Report-2026.txt", nil, true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "deep/Report-2026.txt") {
		t.Fatalf("link from a search result: %d %s", w.Code, w.Body)
	}
	if w := e.request("GET", "/?dir=.", nil, true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="/?dir=deep"`) {
		t.Fatalf("link to the top folder: %d", w.Code)
	}
	if p := e.request("GET", "/search?q=zzzz", nil, true).Body.String(); !strings.Contains(p, "Nothing found") {
		t.Fatalf("empty result page: %s", p)
	}
	if p := e.request("GET", "/search?q=r", nil, true).Body.String(); !strings.Contains(p, "at least 2") {
		t.Fatalf("short query accepted: %s", p)
	}
	if w := e.request("GET", "/search?q=report", nil, false); w.Code != http.StatusSeeOther {
		t.Fatalf("anonymous search: %d", w.Code)
	}
	if p := e.request("GET", "/", nil, true).Body.String(); !strings.Contains(p, `id="share-dialog"`) {
		t.Fatal("home lacks the share dialog")
	}
}

// A folder with more than one page shows the page links above and below the file table.
func TestFolderPagerAboveAndBelowList(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	for i := range pageSize + 1 {
		if _, _, err := e.web.FS.Put(ctx, e.user, fmt.Sprintf("f%04d.txt", i), strings.NewReader("x"), 1, 0, "", vfs.Conditions{}); err != nil {
			t.Fatal(err)
		}
	}
	p := e.request("GET", "/", nil, true).Body.String()
	if n := strings.Count(p, `class="pager"`); n != 2 {
		t.Fatalf("pager rendered %d times, want 2 (above and below the list)", n)
	}
	if top, table := strings.Index(p, `class="pager"`), strings.Index(p, `id="file-list"`); top > table {
		t.Fatal("first pager is below the file table")
	}
}

func TestActivityPageAndPreviewMarkup(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, _, err := e.web.FS.Put(ctx, e.user, "pic.png", strings.NewReader("x"), 1, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	p := e.request("GET", "/activity", nil, true).Body.String()
	if !strings.Contains(p, "You") || !strings.Contains(p, "created") || !strings.Contains(p, "pic.png") {
		t.Fatalf("activity page: %s", p)
	}
	if w := e.request("GET", "/activity", nil, false); w.Code != http.StatusSeeOther {
		t.Fatalf("anonymous activity: %d", w.Code)
	}
	if h := e.request("GET", "/", nil, true).Body.String(); !strings.Contains(h, `data-action="preview"`) || !strings.Contains(h, `id="preview-dialog"`) {
		t.Fatal("home lacks the preview button or dialog")
	}
}

func TestNotificationsPageAndBadge(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.users.Create(ctx, "sharer", "Sharer", "", "sharer-long-password", false); err != nil {
		t.Fatal(err)
	}
	sharer, _ := e.users.ByName(ctx, "sharer")
	if _, err := e.web.FS.Mkdir(ctx, sharer, "gift"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.web.FS.CreateShare(ctx, sharer, "gift", "user", "alice", 1, 0, ""); err != nil {
		t.Fatal(err)
	}
	if b := e.request("GET", "/notifications/count", nil, true).Body.String(); !strings.Contains(b, `"n":1`) {
		t.Fatalf("badge count: %s", b)
	}
	if p := e.request("GET", "/notifications", nil, true).Body.String(); !strings.Contains(p, "Sharer shared “gift” with you") && !strings.Contains(p, "gift") {
		t.Fatalf("notifications page: %s", p)
	}
	if b := e.request("GET", "/notifications/count", nil, true).Body.String(); !strings.Contains(b, `"n":0`) {
		t.Fatalf("not marked seen: %s", b)
	}
	if p := e.request("GET", "/shares?tab=incoming", nil, true).Body.String(); !strings.Contains(p, "Shared with you") || !strings.Contains(p, "sharer") {
		t.Fatalf("incoming shares missing: %s", p)
	}
	if w := e.request("GET", "/notifications/count", nil, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous count: %d", w.Code)
	}
}

func TestProfileTheme(t *testing.T) {
	e := browserServer(t, "/cloud")
	page := func() string { return e.request("GET", "/cloud/account", nil, true).Body.String() }
	if !strings.Contains(page(), `name="theme" value="dark" checked`) {
		t.Fatal("expected dark theme for a new account")
	}
	for _, theme := range []string{"light", "dark", "auto"} {
		w := e.request("POST", "/cloud/account/profile", form("display_name", "Example", "theme", theme), true)
		attr := `data-theme="` + theme + `"`
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), attr) ||
			!strings.Contains(page(), `name="theme" value="`+theme+`" checked`) ||
			!strings.Contains(e.request("GET", "/cloud/", nil, true).Body.String(), attr) {
			t.Fatalf("theme %q did not apply on save, reload and file browsing", theme)
		}
	}
	if w := e.request("POST", "/cloud/account/profile", form("display_name", "Legacy"), true); w.Code != http.StatusOK {
		t.Fatalf("profile without theme: %d", w.Code)
	}
	for _, bad := range []string{"", "neon"} {
		w := e.request("POST", "/cloud/account/profile", form("display_name", "Changed", "theme", bad), true)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("accepted invalid theme %q: %d", bad, w.Code)
		}
	}
	user, err := e.web.Auth.Users.ByID(t.Context(), e.user.ID)
	if err != nil || user.Theme != "auto" || user.DisplayName != "Legacy" {
		t.Fatalf("unexpected profile after legacy or invalid submission: %v", err)
	}
}

func TestSessionsProfileAndPasswordSignOut(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	other := func() *http.Cookie {
		rec := httptest.NewRecorder()
		if err := e.web.Auth.StartSession(rec, httptest.NewRequest("GET", "http://example.test/", nil), e.user); err != nil {
			t.Fatal(err)
		}
		return rec.Result().Cookies()[0]
	}
	works := func(c *http.Cookie) bool {
		r := httptest.NewRequest("GET", "http://example.test/account", nil)
		r.AddCookie(c)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w.Code == http.StatusOK
	}
	c1 := other()
	page := e.request("GET", "/account?tab=sessions", nil, true).Body.String()
	ids := regexp.MustCompile(`/account/sessions/(\d+)/revoke`).FindAllStringSubmatch(page, -1)
	if !strings.Contains(page, "(this browser)") || len(ids) < 1 {
		t.Fatalf("sessions section: %s", page)
	}
	if w := e.request("POST", "/account/sessions/"+ids[0][1]+"/revoke", form(), true); w.Code != http.StatusSeeOther {
		t.Fatalf("revoke: %d", w.Code)
	}
	if works(c1) {
		t.Fatal("revoked session still works")
	}
	if w := e.request("POST", "/account/sessions/999999/revoke", form(), true); w.Code != http.StatusNotFound {
		t.Fatalf("unknown session: %d", w.Code)
	}

	c2 := other()
	if w := e.request("POST", "/account/password", form("current", "browser-password", "new", "brand-new-password", "confirm", "brand-new-password"), true); w.Code != http.StatusOK {
		t.Fatalf("password change: %d %s", w.Code, w.Body)
	} else if !strings.Contains(w.Body.String(), `?tab=password" aria-current="page"`) {
		t.Fatal("password change must stay on the password tab")
	}
	if works(c2) {
		t.Fatal("password change left another browser signed in")
	}
	if w := e.request("GET", "/account", nil, true); w.Code != http.StatusOK {
		t.Fatal("password change signed out the current browser")
	}

	if w := e.request("POST", "/account/profile", form("display_name", "Alice Q", "email", "alice@example.test"), true); w.Code != http.StatusOK {
		t.Fatalf("profile: %d", w.Code)
	}
	if u, _ := e.users.ByName(ctx, "alice"); u.DisplayName != "Alice Q" || u.Email != "alice@example.test" {
		t.Fatalf("profile not stored: %+v", u)
	}
	if w := e.request("POST", "/account/profile", form("display_name", "x", "email", "not-an-email"), true); w.Code != http.StatusBadRequest {
		t.Fatalf("bad email accepted: %d", w.Code)
	}
}

func TestFavorites(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.web.FS.Mkdir(ctx, e.user, "dir"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.web.FS.Put(ctx, e.user, "dir/star.txt", strings.NewReader("x"), 1, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	if w := e.request("POST", "/favorites", form("path", "dir/star.txt"), true); w.Code != http.StatusNoContent {
		t.Fatalf("toggle on: %d", w.Code)
	}
	if p := e.request("GET", "/favorites", nil, true).Body.String(); !strings.Contains(p, "star.txt") || !strings.Contains(p, "Home/dir") {
		t.Fatalf("favorites page: %s", p)
	}
	if p := e.request("GET", "/?dir=dir", nil, true).Body.String(); !strings.Contains(p, `aria-pressed="true"`) {
		t.Fatalf("star not shown as set: %s", p)
	}
	if w := e.request("POST", "/favorites", form("path", "nope.txt"), true); w.Code != http.StatusNotFound {
		t.Fatalf("unknown path: %d", w.Code)
	}
	if w := e.request("POST", "/favorites", form("path", "dir/star.txt"), true); w.Code != http.StatusNoContent {
		t.Fatalf("toggle off: %d", w.Code)
	}
	if p := e.request("GET", "/favorites", nil, true).Body.String(); strings.Contains(p, "star.txt") {
		t.Fatal("favorite not removed")
	}
	if w := e.request("POST", "/favorites", form("path", "dir"), false); w.Code != http.StatusForbidden {
		t.Fatalf("anonymous toggle: %d", w.Code)
	}
}

func TestThumbnails(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	img := image.NewNRGBA(image.Rect(0, 0, 300, 150))
	for x := 0; x < 300; x++ {
		for y := 0; y < 150; y++ {
			img.Set(x, y, color.NRGBA{uint8(x), uint8(y), 80, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.web.FS.Put(ctx, e.user, "pic.png", bytes.NewReader(buf.Bytes()), int64(buf.Len()), 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.web.FS.Put(ctx, e.user, "fake.png", strings.NewReader("not an image"), 12, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	w := e.request("GET", "/thumb?path=pic.png", nil, true)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("thumb: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	out, err := jpeg.Decode(w.Body)
	if err != nil || out.Bounds().Dx() != 96 || out.Bounds().Dy() != 48 {
		t.Fatalf("thumb size: %v %v", out.Bounds(), err)
	}
	// The thumbnail is now cached on disk: a second request must come from there, even if the source file is gone.
	n, err := e.web.FS.Stat(ctx, e.user, "pic.png")
	if err != nil {
		t.Fatal(err)
	}
	cache := e.web.thumbFile(n.Entry.StorageID, n.Entry.ID, n.Entry.ETag)
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("thumbnail not cached: %v", err)
	}
	if err := os.WriteFile(cache, []byte("cached-bytes"), 0o640); err != nil {
		t.Fatal(err)
	}
	if w2 := e.request("GET", "/thumb?path=pic.png", nil, true); w2.Body.String() != "cached-bytes" {
		t.Fatalf("second request did not use the cache: %q", w2.Body.String())
	}
	if err := os.WriteFile(cache, w.Body.Bytes(), 0o640); err != nil {
		t.Fatal(err)
	}
	SweepThumbs(e.web.Files.DataDir, -time.Minute)
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatal("SweepThumbs kept an old thumbnail")
	}
	r := httptest.NewRequest("GET", "http://example.test/thumb?path=pic.png", nil)
	r.AddCookie(e.cookie)
	r.Header.Set("If-None-Match", w.Header().Get("ETag"))
	if rec := httptest.NewRecorder(); func() int { e.h.ServeHTTP(rec, r); return rec.Code }() != http.StatusNotModified {
		t.Fatal("no 304 on revalidation")
	}
	for _, bad := range []string{"/thumb?path=fake.png", "/thumb?path=missing.png", "/thumb?path=../x.png", "/thumb?path=pic.txt"} {
		if w := e.request("GET", bad, nil, true); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}
	if w := e.request("GET", "/thumb?path=pic.png", nil, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous thumb: %d", w.Code)
	}

	// A hit refreshes the cache file's age only when it is more than a day old.
	e.request("GET", "/thumb?path=pic.png", nil, true) // makes the cache file again after the sweep above
	for _, c := range []struct {
		age  time.Duration
		want bool
	}{{48 * time.Hour, true}, {time.Hour, false}} {
		at := time.Now().Add(-c.age)
		if err := os.Chtimes(cache, at, at); err != nil {
			t.Fatal(err)
		}
		e.request("GET", "/thumb?path=pic.png", nil, true)
		fi, err := os.Stat(cache)
		if err != nil {
			t.Fatal(err)
		}
		if refreshed := time.Since(fi.ModTime()) < 30*time.Minute; refreshed != c.want {
			t.Fatalf("cache file %v old: refreshed=%v, want %v", c.age, refreshed, c.want)
		}
	}

	// A file that can't be thumbnailed leaves a marker: not retried for 4 hours, retried after, bad after 24 hours.
	fn, err := e.web.FS.Stat(ctx, e.user, "fake.png")
	if err != nil {
		t.Fatal(err)
	}
	slot := e.web.thumbFile(fn.Entry.StorageID, fn.Entry.ID, fn.Entry.ETag)
	marker := func() string { b, _ := os.ReadFile(slot); return string(b) }
	setMarker := func(first, last time.Duration) {
		now := time.Now()
		m := fmt.Sprintf("F%d,%d", now.Add(-first).Unix(), now.Add(-last).Unix())
		if err := os.WriteFile(slot, []byte(m), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	get := func() int { return e.request("GET", "/thumb?path=fake.png", nil, true).Code }
	if !strings.HasPrefix(marker(), "F") {
		t.Fatalf("no failure marker after the first failed attempt: %q", marker())
	}
	setMarker(time.Hour, time.Hour)
	before := marker()
	if get() != http.StatusNotFound || marker() != before {
		t.Fatal("retried before 4 hours")
	}
	setMarker(5*time.Hour, 5*time.Hour)
	before = marker()
	if get() != http.StatusNotFound || marker() == before || !strings.HasPrefix(marker(), "F") {
		t.Fatalf("no retry after 4 hours: %q", marker())
	}
	e.web.ThumbRetryAfter, e.web.ThumbGiveUpAfter = time.Hour, 2*time.Hour // configurable: 90 minutes is now past the retry time
	setMarker(90*time.Minute, 90*time.Minute)
	before = marker()
	if get() != http.StatusNotFound || marker() == before {
		t.Fatalf("custom retry time ignored: %q", marker())
	}
	setMarker(3*time.Hour, 90*time.Minute)
	if get() != http.StatusNotFound || marker() != "B" {
		t.Fatalf("custom give-up time ignored: %q", marker())
	}
	e.web.ThumbRetryAfter, e.web.ThumbGiveUpAfter = 0, 0
	setMarker(25*time.Hour, 5*time.Hour)
	if get() != http.StatusNotFound || marker() != "B" {
		t.Fatalf("not marked bad after 24 hours: %q", marker())
	}
	if get() != http.StatusNotFound || marker() != "B" {
		t.Fatal("a bad file was retried")
	}
}

// Every script a template references must be served; a 404 script fails silently in the browser.
func TestStaticScriptsAreServed(t *testing.T) {
	e := browserServer(t, "")
	entries, err := tmplFS.ReadDir("static")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range entries {
		if strings.HasSuffix(f.Name(), ".js") {
			if w := e.request("GET", "/static/"+f.Name(), nil, false); w.Code != http.StatusOK {
				t.Errorf("/static/%s: %d", f.Name(), w.Code)
			}
		}
	}
}

// The browser loads the icons before anyone signs in, also behind a path prefix.
func TestIconsAreServedWithoutSignIn(t *testing.T) {
	e := browserServer(t, "/cloud")
	page := e.request("GET", "/cloud/login", nil, false).Body.String()
	for _, name := range []string{"favicon.png", "apple-touch-icon.png"} {
		if !strings.Contains(page, `href="/cloud/static/`+name+`"`) {
			t.Errorf("login page does not link %s", name)
		}
		w := e.request("GET", "/cloud/static/"+name, nil, false)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" || !strings.HasPrefix(w.Body.String(), "\x89PNG") {
			t.Errorf("%s: %d %q", name, w.Code, w.Header().Get("Content-Type"))
		}
	}
	entries, err := tmplFS.ReadDir("templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range entries {
		b, _ := tmplFS.ReadFile("templates/" + f.Name())
		if f.Name() != "layout.html" && strings.Contains(string(b), `{{template "head" `) != strings.Contains(string(b), `{{template "head-end" .}}`) {
			t.Errorf("%s: head without head-end", f.Name())
		}
	}
}

func TestZipSafeName(t *testing.T) {
	for n, want := range map[string]bool{"a.txt": true, "dir": true, "": false, ".": false, "..": false, `..\x`: false, `a\b`: false} {
		if zipSafeName(n) != want {
			t.Errorf("zipSafeName(%q) = %v, want %v", n, !want, want)
		}
	}
}

func TestConfirmFormsDoNotUseInlineHandlers(t *testing.T) {
	// The page CSP blocks inline handlers, so a delete form with onsubmit would lose its confirmation.
	ents, _ := tmplFS.ReadDir("templates")
	for _, f := range ents {
		b, _ := tmplFS.ReadFile("templates/" + f.Name())
		if regexp.MustCompile(`\son(submit|click|change)=`).Match(b) {
			t.Errorf("%s has an inline event handler", f.Name())
		}
	}
}

func TestTransferJob(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	for _, d := range []string{"a", "dst"} {
		if _, err := e.web.FS.Mkdir(ctx, e.user, d); err != nil {
			t.Fatal(err)
		}
	}
	body := `{"op":"copy","dest":"dst","paths":["a","missing"]}`
	if w := e.request("POST", "/jobs", strings.NewReader(body), false); w.Code != http.StatusForbidden {
		t.Fatalf("anonymous job: %d", w.Code)
	}
	if w := e.request("POST", "/jobs", strings.NewReader(`{"op":"rm","paths":["a"]}`), true); w.Code != http.StatusBadRequest {
		t.Fatalf("bad op: %d", w.Code)
	}
	if w := e.request("POST", "/jobs", strings.NewReader(body), true); w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var last string
	for i := 0; i < 100; i++ {
		last = e.request("GET", "/jobs", nil, true).Body.String()
		if strings.Contains(last, `"state":"failed"`) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(last, `"files_done"`) || !strings.Contains(last, `"done":2`) || !strings.Contains(last, "missing:") {
		t.Fatalf("job result: %s", last)
	}
	if _, err := e.web.FS.Stat(ctx, e.user, "dst/a"); err != nil {
		t.Fatalf("copy missing: %v", err)
	}
}

func TestTransferJobConflicts(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	put := func(p, body string) {
		if _, _, err := e.web.FS.Put(ctx, e.user, p, strings.NewReader(body), int64(len(body)), 0, "", vfsNoCond); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.web.FS.Mkdir(ctx, e.user, "dst"); err != nil {
		t.Fatal(err)
	}
	put("a.txt", "new")
	put("dst/a.txt", "old")
	run := func(conflict string) string {
		body := `{"op":"copy","dest":"dst","paths":["a.txt"],"conflict":"` + conflict + `"}`
		if w := e.request("POST", "/jobs", strings.NewReader(body), true); w.Code != http.StatusOK {
			t.Fatalf("start: %d %s", w.Code, w.Body)
		}
		for i := 0; i < 100; i++ {
			out := e.request("GET", "/jobs", nil, true).Body.String()
			if !strings.Contains(out, `"state":"running"`) {
				return out
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("job did not finish")
		return ""
	}
	read := func(p string) string {
		node, err := e.web.FS.Stat(ctx, e.user, p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		be, err := e.web.Files.Backend(ctx, node.Entry.StorageID)
		if err != nil {
			t.Fatal(err)
		}
		rc, err := be.Open(ctx, node.Entry.Path)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return string(b)
	}
	if out := run("skip"); !strings.Contains(out, `"skipped":1`) || read("dst/a.txt") != "old" {
		t.Fatalf("skip: %s", out)
	}
	run("rename")
	if read("dst/a (2).txt") != "new" || read("dst/a.txt") != "old" {
		t.Fatal("rename did not keep both")
	}
	run("replace")
	if read("dst/a.txt") != "new" {
		t.Fatal("replace did not replace")
	}
}

func TestActivityPaging(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	for i := 0; i < 130; i++ {
		if _, err := e.web.FS.Mkdir(ctx, e.user, fmt.Sprintf("d%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	first := e.request("GET", "/activity", nil, true).Body.String()
	m := regexp.MustCompile(`activity\?before=(\d+)`).FindStringSubmatch(first)
	if m == nil || !strings.Contains(first, "Home/d129") || strings.Contains(first, "Home/d029<") {
		t.Fatalf("first page: older link %v", m)
	}
	second := e.request("GET", "/activity?before="+m[1], nil, true).Body.String()
	if !strings.Contains(second, "Home/d029") || !strings.Contains(second, "Home/d000") || strings.Contains(second, "Home/d129") {
		t.Fatalf("second page does not hold the older rows: %s", second)
	}
	// Newer goes back to the first page, and the search keeps only matching rows and survives paging
	back := regexp.MustCompile(`activity\?after=(\d+)`).FindStringSubmatch(second)
	if back == nil {
		t.Fatal("no Newer link on the second page")
	}
	again := e.request("GET", "/activity?after="+back[1], nil, true).Body.String()
	if !strings.Contains(again, "Home/d129") || strings.Contains(again, "Home/d029<") || regexp.MustCompile(`activity\?after=`).MatchString(again) {
		t.Fatalf("newer page: %s", again)
	}
	found := e.request("GET", "/activity?q=D05", nil, true).Body.String()
	if !strings.Contains(found, "Home/d050") || strings.Contains(found, "Home/d129") || strings.Contains(found, "Home/d049") {
		t.Fatalf("search: %s", found)
	}
	if none := e.request("GET", "/activity?q=zzz%25", nil, true).Body.String(); !strings.Contains(none, "Nothing matches") {
		t.Fatalf("search without hits: %s", none)
	}
}

func TestCancelQueuedTransfer(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	for _, d := range []string{"a", "dst"} {
		if _, err := e.web.FS.Mkdir(ctx, e.user, d); err != nil {
			t.Fatal(err)
		}
	}
	e.web.jobs.mu.Lock()
	e.web.jobs.sem = make(chan struct{}, 1)
	e.web.jobs.mu.Unlock()
	e.web.jobs.sem <- struct{}{} // every slot busy: the new job has to wait
	w := e.request("POST", "/jobs", strings.NewReader(`{"op":"move","dest":"dst","paths":["a"]}`), true)
	var j struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil || j.ID == "" {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	if c := e.request("POST", "/jobs/"+j.ID+"/cancel", nil, true); c.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d", c.Code)
	}
	var out string
	for i := 0; i < 100 && !strings.Contains(out, `"cancelled"`); i++ {
		time.Sleep(20 * time.Millisecond)
		out = e.request("GET", "/jobs", nil, true).Body.String()
	}
	<-e.web.jobs.sem
	if !strings.Contains(out, `"state":"cancelled"`) || !strings.Contains(out, `"done":0`) {
		t.Fatalf("queued job was not cancelled: %s", out)
	}
	if _, err := e.web.FS.Stat(ctx, e.user, "a"); err != nil {
		t.Fatalf("source moved after cancel: %v", err)
	}
}

func TestJobCapPerUser(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.web.FS.Mkdir(context.Background(), e.user, "a"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxJobsPerUser; i++ {
		e.web.jobs.add(&job{ID: fmt.Sprint(i), State: "running", userID: e.user.ID})
	}
	if w := e.request("POST", "/jobs", strings.NewReader(`{"op":"copy","dest":"","paths":["a"]}`), true); w.Code != http.StatusTooManyRequests {
		t.Fatalf("job over the cap: %d", w.Code)
	}
}

func TestRevokeAccessSignsOutEverywhere(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	tok, err := e.users.NewAppPassword(ctx, e.user.ID, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/", nil, true); w.Code != http.StatusOK {
		t.Fatalf("session before: %d", w.Code)
	}
	if err := e.users.RevokeAccess(ctx, e.user.ID); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/", nil, true); w.Code == http.StatusOK {
		t.Fatal("browser session survived the reset")
	}
	if _, ok, _ := e.users.CheckAppPassword(ctx, "alice", tok); ok {
		t.Fatal("app password survived the reset")
	}
}

func TestAppPasswordLastUsedWrittenHourly(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	tok, _ := e.users.NewAppPassword(ctx, e.user.ID, "laptop")
	lastUsed := func() (v int64) {
		e.users.DB.QueryRow(ctx, `SELECT last_used FROM app_passwords WHERE user_id = ?`, e.user.ID).Scan(&v)
		return v
	}
	e.users.CheckAppPassword(ctx, "alice", tok)
	first := lastUsed()
	if first == 0 {
		t.Fatal("first use not recorded")
	}
	e.users.DB.Exec(ctx, `UPDATE app_passwords SET last_used = ? WHERE user_id = ?`, first-60, e.user.ID)
	e.users.CheckAppPassword(ctx, "alice", tok)
	if lastUsed() != first-60 {
		t.Fatal("last_used rewritten within the hour")
	}
}

func TestJobStopsForDisabledAccount(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	for _, d := range []string{"a", "dst"} {
		if _, err := e.web.FS.Mkdir(ctx, e.user, d); err != nil {
			t.Fatal(err)
		}
	}
	e.web.jobs.mu.Lock()
	e.web.jobs.sem = make(chan struct{}, 1)
	e.web.jobs.mu.Unlock()
	e.web.jobs.sem <- struct{}{} // hold the only slot so the job waits
	if w := e.request("POST", "/jobs", strings.NewReader(`{"op":"move","dest":"dst","paths":["a"]}`), true); w.Code != http.StatusOK {
		t.Fatalf("start: %d", w.Code)
	}
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", false, true, 0); err != nil {
		t.Fatal(err)
	}
	<-e.web.jobs.sem
	var jobs []job
	for i := 0; i < 100; i++ {
		jobs = e.web.jobs.forUser(e.user.ID)
		if len(jobs) == 1 && jobs[0].State != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(jobs) != 1 || jobs[0].Done != 0 || !strings.Contains(jobs[0].Error, "disabled") {
		t.Fatalf("job of a disabled account: %+v", jobs)
	}
	if _, err := e.files.Get(ctx, e.user.HomeStorageID, "a"); err != nil { // vfs refuses a disabled user, so ask files
		t.Fatalf("source moved: %v", err)
	}
}

// A refused password or group must leave the whole user unchanged, not only the refused part.
func TestAdminUserSaveIsNotHalfDone(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	carol, err := e.users.Create(ctx, "carol", "Carol", "", "carols-long-password", false)
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.users.CreateGroup(ctx, "staff")
	if err != nil {
		t.Fatal(err)
	}
	path := "/admin/users/" + strconv.FormatInt(carol.ID, 10)
	gid := strconv.FormatInt(g.ID, 10)
	for _, tc := range []struct{ group, password, want string }{
		{gid, "9-chars!!", users.ErrWeakPassword.Error()},
		{"9999", "a-new-long-password", users.ErrNotFound.Error()},
		{"x", "a-new-long-password", errBadForm.Error()},
	} {
		res := e.request("POST", path, form("display_name", "Changed", "disabled", "on", "group", tc.group, "password", tc.password), true)
		if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), tc.want) {
			t.Fatalf("%q: status %d without %q", tc.group, res.Code, tc.want)
		}
		u, err := e.users.ByID(ctx, carol.ID)
		if err != nil || u.Disabled || u.DisplayName != "Carol" || !u.CredentialsEqual(carol) {
			t.Fatalf("%q: user half saved: %+v, %v", tc.group, u, err)
		}
	}
	res := e.request("POST", path, form("display_name", "Changed", "disabled", "on", "group", gid, "password", "a-new-long-password"), true)
	if res.Code != http.StatusSeeOther {
		t.Fatalf("valid save: %d", res.Code)
	}
	old := *carol
	old.Disabled = true // CredentialsEqual then differs only by the password
	u, err := e.users.ByID(ctx, carol.ID)
	if err != nil || !u.Disabled || u.DisplayName != "Changed" || u.CredentialsEqual(&old) {
		t.Fatalf("valid save not applied: %+v, %v", u, err)
	}
	if groups, err := e.users.Memberships(ctx, carol.ID); err != nil || len(groups) != 1 || groups[0].ID != g.ID {
		t.Fatalf("groups not saved: %+v, %v", groups, err)
	}
}

func TestTrashPages(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, _, err := e.web.FS.Put(ctx, e.user, "old.txt", strings.NewReader("x"), 1, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	if err := e.web.FS.Delete(ctx, e.user, "old.txt", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(ctx, `UPDATE trash SET deleted_at = 1`); err != nil {
		t.Fatal(err)
	}
	items, err := e.web.FS.TrashItems(ctx, e.user)
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	for i := range pageSize + 4 {
		name := fmt.Sprintf("f%d", i)
		if _, err := e.files.DB.Exec(ctx, `INSERT INTO trash (owner_id, root_file_id, storage_id, blob_path, original_path, view_path, is_dir, size, deleted_at)
			SELECT owner_id, root_file_id, storage_id, ?, ?, ?, is_dir, size, 2 FROM trash WHERE id = ?`, ".ncc/trash/"+name, name, name, items[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	page := func(query string, rows int) string {
		t.Helper()
		body := e.request("GET", "/trash"+query, nil, true).Body.String()
		if n := strings.Count(body, `/restore">`); n != rows {
			t.Fatalf("%q: %d rows, want %d", query, n, rows)
		}
		if n := strings.Count(body, `class="pager"`); n != 2 {
			t.Fatalf("%q: %d pagers", query, n)
		}
		return body
	}
	page("", pageSize)
	page("?page=2", 5)
	if p := page("?page=99", 5); !strings.Contains(p, `name="page" value="2"`) {
		t.Fatal("page 99 is not the last page")
	}
	w := e.request("POST", fmt.Sprintf("/trash/%d/restore", items[0].ID), form("page", "2"), true)
	if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || loc != "/trash?m=Restored.&page=2" {
		t.Fatalf("restore: %d %s", w.Code, loc)
	}
}

// The form shows masked keys as hints only, and only an administrator can change them.
func TestMountKeysForm(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if err := e.web.FS.AddS3Mount(ctx, "Cloud", vfs.S3Mount{Endpoint: "127.0.0.1:1", Bucket: "b", AccessKey: "OLDACCESSKEY1234", SecretKey: "old-secret-key-abcd"}, "all", "", false, false); err != nil {
		t.Fatal(err)
	}
	ms, err := e.web.FS.Mounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/admin/mounts/%d/keys", ms[0].ID)
	if w := e.request("POST", path, form("access_key", "NEWACCESSKEY5678"), true); w.Code != http.StatusForbidden {
		t.Fatalf("not an administrator: %d", w.Code)
	}
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	body := e.request("GET", "/admin?tab=mounts", nil, true).Body.String()
	for _, want := range []string{`action="` + path + `"`, `placeholder="******1234"`, `placeholder="******abcd"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
	// No answer to a browser holds a real key, stored or just entered.
	check := func(name, body string) {
		t.Helper()
		for _, leak := range []string{"OLDACCESSKEY", "old-secret", "NEWACCESSKEY", "new-secret", `value="******`} {
			if strings.Contains(body, leak) {
				t.Errorf("%s contains %s", name, leak)
			}
		}
	}
	for _, tab := range []string{"mounts", "slm", "quarantine", "perf", "groups", "folders", "sso", "users"} {
		check(tab, e.request("GET", "/admin?tab="+tab, nil, true).Body.String())
	}
	for _, api := range []string{"/api/admin/slm/policies", "/admin/perf"} {
		check(api, e.request("GET", api, nil, true).Body.String())
	}
	w := e.request("POST", path, form("access_key", "NEWACCESSKEY5678", "secret_key", "new-secret-key-efgh"), true)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unreachable bucket: %d", w.Code)
	}
	check("refused change", w.Body.String())
	both := form("point", "Cloud", "scope", "all", "read_only", "on", "slm_only", "on")
	if w := e.request("POST", strings.TrimSuffix(path, "/keys"), both, true); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot be read-only") {
		t.Fatalf("read-only mirror destination: %d", w.Code)
	}
	if w := e.request("POST", path, form(), true); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "enter a new access key") {
		t.Fatalf("empty form: %d", w.Code)
	}
}

func TestSLMOnlyMountHidesScope(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	post := func(path string, kv ...string) int { return e.request("POST", path, form(kv...), true).Code }
	if c := post("/admin/groups", "name", "staff"); c != http.StatusSeeOther {
		t.Fatalf("create group: %d", c)
	}
	dir := t.TempDir()
	if c := post("/admin/mounts", "point", "Team", "root", dir, "scope", "group", "scope_name", "staff"); c != http.StatusSeeOther {
		t.Fatalf("add mount: %d", c)
	}
	ms, err := e.web.FS.Mounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/admin/mounts/%d", ms[0].ID)
	check := func(scope, shown string) {
		t.Helper()
		if ms, err := e.web.FS.Mounts(ctx); err != nil || ms[0].Scope != scope {
			t.Fatalf("scope in database: %+v %v, want %s", ms, err, scope)
		}
		if body := e.request("GET", "/admin?tab=mounts", nil, true).Body.String(); !strings.Contains(body, `<span class="hide-sm">`+shown+`</span>`) {
			t.Fatalf("list lacks %s", shown)
		}
	}
	check("group:staff", "group:staff")
	for _, sc := range [][2]string{{"group", "staff"}, {"user", e.user.Username}} {
		scope := sc[0] + ":" + sc[1]
		if c := post(path, "point", "Team", "path", dir, "scope", sc[0], "scope_name", sc[1], "slm_only", "on"); c != http.StatusSeeOther {
			t.Fatalf("mark: %d", c)
		}
		check(scope, "SLM_Internal")
		if c := post(path, "point", "Team", "path", dir, "scope", sc[0], "scope_name", sc[1]); c != http.StatusSeeOther {
			t.Fatalf("unmark: %d", c)
		}
		check(scope, scope)
	}
	if c := post(path, "point", "Team", "path", dir, "scope", "user", "scope_name", ""); c != http.StatusBadRequest {
		t.Fatalf("empty name accepted on save: %d", c)
	}
	if c := post(path, "point", "Team", "path", dir, "scope", "user", "scope_name", "", "slm_only", "on"); c != http.StatusSeeOther {
		t.Fatalf("marked save with empty name: %d", c)
	}
	check("everyone", "SLM_Internal")
	other := t.TempDir()
	if c := post("/admin/mounts", "point", "Backup", "root", other, "scope", "user", "scope_name", ""); c != http.StatusBadRequest {
		t.Fatalf("empty name accepted on add: %d", c)
	}
	if c := post("/admin/mounts", "point", "Backup", "root", other, "scope", "user", "scope_name", "", "slm_only", "on"); c != http.StatusSeeOther {
		t.Fatalf("add marked mount with empty name: %d", c)
	}
}

// TestLinkFolderIsPaged keeps a public link to a big folder from rendering every item: the page needs no account
// and can be retried freely, so it lists 200 per page like the home page.
func TestLinkFolderIsPaged(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	for _, dir := range []string{"many", "many/sub"} {
		if _, err := e.web.FS.Mkdir(ctx, e.user, dir); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 201 {
		for _, name := range []string{"many/f" + strconv.Itoa(i) + ".txt", "many/sub/f" + strconv.Itoa(i) + ".txt"} {
			if _, _, err := e.web.FS.Put(ctx, e.user, name, strings.NewReader("x"), 1, 0, "", vfsNoCond); err != nil {
				t.Fatal(err)
			}
		}
	}
	tok := regexp.MustCompile(`/s/[0-9a-f]+`).FindString(e.request("POST", "/shares", form("path", "many", "type", "link"), true).Body.String())
	if tok == "" {
		t.Fatal("no link created")
	}
	rows := func(b string) int { return strings.Count(b, "<tr><td><a") }
	first := e.request("GET", tok, nil, false).Body.String()
	if n := rows(first); n != 200 { // the "sub" folder plus 199 files: folders sort first
		t.Fatalf("first link page has %d rows, want 200", n)
	}
	if !strings.Contains(first, "202 items") || !strings.Contains(first, tok+"?page=2") {
		t.Fatal("first link page lacks the total or the pager")
	}
	if n := rows(e.request("GET", tok+"?page=2", nil, false).Body.String()); n != 2 {
		t.Fatalf("second link page has %d rows, want 2", n)
	}
	sub := e.request("GET", tok+"/sub", nil, false).Body.String()
	if n := rows(sub); n != 200 {
		t.Fatalf("first subfolder page has %d rows, want 200", n)
	}
	if !strings.Contains(sub, tok+"/sub?page=2") {
		t.Fatal("subfolder pager loses the folder path")
	}
	if n := rows(e.request("GET", tok+"/sub?page=2", nil, false).Body.String()); n != 1 {
		t.Fatalf("second subfolder page has %d rows, want 1", n)
	}
}
