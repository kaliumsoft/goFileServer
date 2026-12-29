package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"ncclone/internal/config"
	"ncclone/internal/dbtest"
)

// TestClientFlow drives the server the way the Nextcloud desktop client does.
// Runs on SQLite; also on Postgres when NCCLONE_TEST_PG holds a test DSN.
func TestClientFlow(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv("NCCLONE_TEST_PG", "")
		clientFlow(t)
	})
	if os.Getenv("NCCLONE_TEST_PG") != "" {
		t.Run("postgres", clientFlow)
	}
}

type env struct {
	t       *testing.T
	url     string
	user    string
	pass    string
	dataDir string
}

func (e *env) do(method, path string, body io.Reader, hdr ...string) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if e.pass != "" {
		req.SetBasicAuth(e.user, e.pass)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *env) expect(res *http.Response, code int) string {
	e.t.Helper()
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != code {
		e.t.Fatalf("%s %s: got %d want %d: %s", res.Request.Method, res.Request.URL.Path, res.StatusCode, code, b)
	}
	return string(b)
}

const davRoot = "/remote.php/dav/files/admin"

var (
	reETag   = regexp.MustCompile(`<d:getetag>&#34;([^&<]+)&#34;</d:getetag>|<d:getetag>"([^"<]+)"</d:getetag>`)
	reFileID = regexp.MustCompile(`<oc:fileid>(\d+)</oc:fileid>`)
)

func first(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return m[1] + m[len(m)-1]
}

func (e *env) propfind(path, depth string) string {
	return e.expect(e.do("PROPFIND", davRoot+path, nil, "Depth", depth), http.StatusMultiStatus)
}

func clientFlow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NCCLONE_ADMIN_USER", "admin")
	t.Setenv("NCCLONE_ADMIN_PASSWORD", "correct-horse-battery")

	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	cfg := &config.Config{BaseURL: srv.URL, DataDir: dir}
	d := dbtest.Open(t)
	ap, err := newServer(context.Background(), cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	h = ap.handler
	e := &env{t: t, url: srv.URL, user: "admin", dataDir: dir}

	if s := e.expect(e.do("GET", "/healthz", nil), 200); s != "ok\n" {
		t.Fatalf("healthz: %q", s)
	}

	e2 := &env{t: t, url: srv.URL, user: "admin", pass: "correct-horse-battery", dataDir: dir}
	e2.expect(e2.do("HEAD", davRoot+"/", nil), 200)

	e.expect(e.do("GET", "/index.php/204", nil), 204)

	// status.php
	if s := e.expect(e.do("GET", "/status.php", nil), 200); !strings.Contains(s, `"installed":true`) {
		t.Fatalf("status: %s", s)
	}

	// --- Login Flow v2 -------------------------------------------------------
	var start struct {
		Poll  struct{ Token, Endpoint string }
		Login string
	}
	json.Unmarshal([]byte(e.expect(e.do("POST", "/index.php/login/v2", nil), 200)), &start)
	poll := func() *http.Response {
		return e.do("POST", "/index.php/login/v2/poll", strings.NewReader("token="+start.Poll.Token),
			"Content-Type", "application/x-www-form-urlencoded")
	}
	e.expect(poll(), 404) // pending

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	res, err := browser.Get(start.Login) // not logged in -> login page
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(res.Request.URL.Path, "/login") {
		t.Fatalf("expected login redirect, got %s", res.Request.URL)
	}
	res.Body.Close()
	form := url.Values{"username": {"admin"}, "password": {"wrong-password!"}, "next": {res.Request.URL.Query().Get("next")}}
	req, _ := http.NewRequest("POST", srv.URL+"/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	res, _ = browser.Do(req)
	e.expect(res, 401)

	form.Set("password", "correct-horse-battery")
	req, _ = http.NewRequest("POST", srv.URL+"/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	res, _ = browser.Do(req) // follows redirect back to the grant page
	if page := e.expect(res, 200); !strings.Contains(page, "Grant access") {
		t.Fatalf("grant page: %s", page)
	}
	token := start.Login[strings.LastIndex(start.Login, "/")+1:]

	// Cross-site grant must be refused.
	req, _ = http.NewRequest("POST", srv.URL+"/index.php/login/v2/grant", strings.NewReader("token="+token))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	res, _ = browser.Do(req)
	e.expect(res, 403)

	req.Header.Set("Origin", srv.URL)
	req.Body = io.NopCloser(strings.NewReader("token=" + token))
	res, _ = browser.Do(req)
	e.expect(res, 200)

	var creds struct{ Server, LoginName, AppPassword string }
	json.Unmarshal([]byte(e.expect(poll(), 200)), &creds)
	if creds.LoginName != "admin" || creds.AppPassword == "" || creds.Server != srv.URL {
		t.Fatalf("bad creds %+v", creds)
	}
	e.expect(poll(), 404) // handed out once only
	e.pass = creds.AppPassword

	// --- OCS -----------------------------------------------------------------
	caps := e.expect(e.do("GET", "/ocs/v1.php/cloud/capabilities?format=json", nil, "OCS-APIRequest", "true"), 200)
	if !strings.Contains(caps, `"chunking":"1.0"`) || !strings.Contains(caps, `"statuscode":100`) {
		t.Fatalf("capabilities: %s", caps)
	}
	if u := e.expect(e.do("GET", "/ocs/v2.php/cloud/user?format=json", nil, "OCS-APIRequest", "true"), 200); !strings.Contains(u, `"id":"admin"`) {
		t.Fatalf("user: %s", u)
	}

	// --- WebDAV --------------------------------------------------------------
	rootETag := first(reETag, e.propfind("/", "0"))
	if rootETag == "" {
		t.Fatal("no root etag")
	}
	res = e.do("PUT", davRoot+"/a.txt", strings.NewReader("hello"), "X-OC-MTime", "1700000000",
		"OC-Checksum", "SHA1:aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d")
	e.expect(res, 201)
	if res.Header.Get("X-OC-MTime") != "accepted" || res.Header.Get("OC-FileId") == "" || res.Header.Get("ETag") == "" {
		t.Fatalf("PUT headers: %v", res.Header)
	}
	if got := first(reETag, e.propfind("/", "0")); got == rootETag || got == "" {
		t.Fatal("root etag did not change after upload")
	}
	listing := e.propfind("/", "1")
	for _, want := range []string{"/a.txt</d:href>", "Tue, 14 Nov 2023 22:13:20 GMT", "SHA1:aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d", "<oc:permissions>"} {
		if !strings.Contains(listing, want) {
			t.Fatalf("listing lacks %q:\n%s", want, listing)
		}
	}
	if b := e.expect(e.do("GET", davRoot+"/a.txt", nil), 200); b != "hello" {
		t.Fatalf("GET body %q", b)
	}
	e.expect(e.do("PUT", davRoot+"/a.txt", strings.NewReader("hello2")), 204) // overwrite

	// Rename keeps the file id (the client relies on it to detect moves).
	id := first(reFileID, e.propfind("/a.txt", "0"))
	e.expect(e.do("MKCOL", davRoot+"/docs", nil), 201)
	e.expect(e.do("MKCOL", davRoot+"/docs", nil), 405)
	e.expect(e.do("MOVE", davRoot+"/a.txt", nil, "Destination", srv.URL+davRoot+"/docs/b.txt"), 201)
	if got := first(reFileID, e.propfind("/docs/b.txt", "0")); got != id {
		t.Fatalf("fileid changed on move: %s -> %s", id, got)
	}
	e.expect(e.do("COPY", davRoot+"/docs", nil, "Destination", srv.URL+davRoot+"/docs2"), 201)
	if b := e.expect(e.do("GET", davRoot+"/docs2/b.txt", nil), 200); b != "hello2" {
		t.Fatalf("copied body %q", b)
	}

	// --- Chunked upload v2 ---------------------------------------------------
	up := "/remote.php/dav/uploads/admin/tx-1"
	dst := "Destination"
	dstURL := srv.URL + davRoot + "/docs/big.bin"
	e.expect(e.do("MKCOL", up, nil, dst, dstURL), 201)
	parts := map[string]string{"8": "AAAA", "9": "BBBB", "10": "CC"} // 10 sorts after 9 numerically
	for n, body := range parts {
		e.expect(e.do("PUT", up+"/"+n, strings.NewReader(body), dst, dstURL), 201)
	}
	res = e.do("MOVE", up+"/.file", nil, dst, dstURL, "OC-Total-Length", "10", "X-OC-MTime", "1700000000")
	e.expect(res, 201)
	if res.Header.Get("OC-FileId") == "" {
		t.Fatal("final MOVE lacks OC-FileId")
	}
	if b := e.expect(e.do("GET", davRoot+"/docs/big.bin", nil), 200); b != "AAAABBBBCC" {
		t.Fatalf("assembled %q", b)
	}
	gap := "/remote.php/dav/uploads/admin/tx-gap"
	e.expect(e.do("MKCOL", gap, nil, dst, dstURL), 201)
	for _, n := range []string{"1", "3"} {
		e.expect(e.do("PUT", gap+"/"+n, strings.NewReader("x"), dst, dstURL), 201)
	}
	e.expect(e.do("MOVE", gap+"/.file", nil, dst, dstURL, "OC-Total-Length", "2"), 400)
	// A wrong checksum on the final MOVE is refused and the chunks stay for a retry.
	ck := "/remote.php/dav/uploads/admin/tx-ck"
	e.expect(e.do("MKCOL", ck, nil, dst, dstURL), 201)
	e.expect(e.do("PUT", ck+"/1", strings.NewReader("hello"), dst, dstURL), 201)
	e.expect(e.do("MOVE", ck+"/.file", nil, dst, dstURL, "OC-Total-Length", "5", "OC-Checksum", "SHA1:"+strings.Repeat("0", 40)), 400)
	e.expect(e.do("PUT", ck+"/2", strings.NewReader(""), dst, dstURL), 201)
	if _, err := os.Stat(filepath.Join(dir, "uploads", "1", "tx-1")); !os.IsNotExist(err) {
		t.Fatal("chunk staging dir not cleaned up")
	}

	// --- A wrong OC-Checksum is refused and nothing is stored ----------------
	e.expect(e.do("PUT", davRoot+"/bad.txt", strings.NewReader("hello"), "OC-Checksum", "SHA1:"+strings.Repeat("0", 40)), 400)
	e.expect(e.do("GET", davRoot+"/bad.txt", nil), 404)
	e.expect(e.do("PUT", davRoot+"/good.txt", strings.NewReader("hello"), "OC-Checksum", "SHA1:aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d"), 201)
	e.expect(e.do("DELETE", davRoot+"/good.txt", nil), 204)

	// --- Changes made directly on disk are picked up -------------------------
	before := first(reETag, e.propfind("/", "0"))
	if err := os.WriteFile(filepath.Join(dir, "home", "admin", "docs", "outside.txt"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.propfind("/docs", "1"), "outside.txt") {
		t.Fatal("external file not listed")
	}
	if first(reETag, e.propfind("/", "0")) == before {
		t.Fatal("root etag did not change after external change was discovered")
	}

	// A new file at the root is noticed by a Depth-0 poll alone.
	before = first(reETag, e.propfind("/", "0"))
	if err := os.WriteFile(filepath.Join(dir, "home", "admin", "rootfile.txt"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if first(reETag, e.propfind("/", "0")) == before {
		t.Fatal("Depth-0 root poll missed an on-disk change")
	}

	// Basic credentials cached by a browser must not make cross-site requests work: a foreign Origin is refused,
	// the same Origin and no Origin (desktop clients) are fine.
	e.expect(e.do("PROPFIND", davRoot+"/", nil, "Depth", "0", "Origin", "https://evil.example"), 207)
	e.expect(e.do("MKCOL", davRoot+"/csrf", nil, "Origin", "https://evil.example"), 403)
	e.expect(e.do("GET", davRoot+"/csrf", nil), 404)
	e.expect(e.do("MKCOL", davRoot+"/csrf", nil, "Origin", srv.URL), 201)
	e.expect(e.do("DELETE", davRoot+"/csrf", nil), 204)

	// --- Security ------------------------------------------------------------
	e.expect(e.do("PUT", davRoot+"/.ncc/x", strings.NewReader("x")), 403)                    // reserved folder
	e.expect(e.do("PROPFIND", "/remote.php/dav/files/someoneelse/", nil, "Depth", "0"), 404) // other user's tree
	e.expect(e.do("PROPFIND", davRoot+"/", nil, "Depth", "infinity"), 403)
	if err := os.WriteFile(filepath.Join(dir, "test.db"), []byte("must not be downloadable"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("GET", davRoot+"/..%2f..%2ftest.db", nil), 404)
	e.expect(e.do("MOVE", davRoot+"/docs", nil, dst, srv.URL+davRoot+"/docs/inner"), 403) // into itself
	saved := e.pass
	e.pass = "nope"
	e.expect(e.do("PROPFIND", davRoot+"/", nil, "Depth", "0"), 401)
	e.pass = saved

	// --- Delete --------------------------------------------------------------
	e.expect(e.do("DELETE", davRoot+"/docs", nil), 204)
	e.expect(e.do("PROPFIND", davRoot+"/docs", nil, "Depth", "0"), 404)
	if s := e.propfind("/", "1"); strings.Contains(s, "big.bin") {
		t.Fatal("deleted content still listed")
	}

	// --- Trashbin over DAV -----------------------------------------------------
	const bin = "/remote.php/dav/trashbin/admin/"
	e.expect(e.do("PUT", davRoot+"/bin.txt", strings.NewReader("x")), 201)
	e.expect(e.do("DELETE", davRoot+"/bin.txt", nil), 204)
	tbList := e.expect(e.do("PROPFIND", bin+"trash", nil, "Depth", "1"), http.StatusMultiStatus)
	seg := regexp.MustCompile(`/trash/(bin\.txt\.d\d+)`).FindStringSubmatch(tbList)
	if seg == nil || !strings.Contains(tbList, "<nc:trashbin-original-location>bin.txt<") {
		t.Fatalf("trashbin listing: %s", tbList)
	}
	e.expect(e.do("MOVE", bin+"trash/"+seg[1], nil, dst, srv.URL+bin+"restore/"+seg[1]), 201)
	e.expect(e.do("PROPFIND", davRoot+"/bin.txt", nil, "Depth", "0"), http.StatusMultiStatus)

	// Permanent delete of one trash item, then of the whole trash.
	e.expect(e.do("DELETE", davRoot+"/bin.txt", nil), 204)
	e.expect(e.do("PUT", davRoot+"/bin2.txt", strings.NewReader("y")), 201)
	e.expect(e.do("DELETE", davRoot+"/bin2.txt", nil), 204)
	tbList = e.expect(e.do("PROPFIND", bin+"trash", nil, "Depth", "1"), http.StatusMultiStatus)
	for _, m := range regexp.MustCompile(`/trash/(bin\.txt\.d\d+)`).FindAllStringSubmatch(tbList, 1) {
		e.expect(e.do("DELETE", bin+"trash/"+m[1], nil), 204)
		e.expect(e.do("DELETE", bin+"trash/"+m[1], nil), 404)
	}
	e.expect(e.do("DELETE", bin+"trash", nil), 204)
	if l := e.expect(e.do("PROPFIND", bin+"trash", nil, "Depth", "1"), http.StatusMultiStatus); strings.Contains(l, "bin.txt") || strings.Contains(l, "bin2.txt") {
		t.Fatalf("trash not empty after DELETE: %s", l)
	}

	// --- Locking (Explorer, Finder, Office) ---------------------------------------
	if d := e.do("OPTIONS", davRoot+"/", nil); !strings.Contains(d.Header.Get("DAV"), "2") {
		t.Fatal("DAV class 2 not advertised")
	}
	lockBody := `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner>tester</D:owner></D:lockinfo>`
	e.expect(e.do("PUT", davRoot+"/locked.txt", strings.NewReader("v1")), 201)
	lr := e.do("LOCK", davRoot+"/locked.txt", strings.NewReader(lockBody), "Timeout", "Second-60")
	tok := strings.Trim(lr.Header.Get("Lock-Token"), "<>")
	if body := e.expect(lr, 200); tok == "" || !strings.Contains(body, "tester") {
		t.Fatalf("lock reply: %q %s", tok, body)
	}
	e.expect(e.do("PUT", davRoot+"/locked.txt", strings.NewReader("v2")), http.StatusLocked)
	e.expect(e.do("DELETE", davRoot+"/locked.txt", nil), http.StatusLocked)
	e.expect(e.do("LOCK", davRoot+"/locked.txt", strings.NewReader(lockBody)), http.StatusLocked) // no second exclusive lock
	e.expect(e.do("PUT", davRoot+"/locked.txt", strings.NewReader("v2"), "If", "(<"+tok+">)"), 204)
	e.expect(e.do("LOCK", davRoot+"/locked.txt", nil, "If", "(<"+tok+">)", "Timeout", "Second-120"), 200) // refresh
	e.expect(e.do("UNLOCK", davRoot+"/locked.txt", nil, "Lock-Token", "<"+tok+">"), 204)
	e.expect(e.do("PUT", davRoot+"/locked.txt", strings.NewReader("v3")), 204)
	e.expect(e.do("UNLOCK", davRoot+"/locked.txt", nil, "Lock-Token", "<"+tok+">"), http.StatusConflict)
	e.expect(e.do("LOCK", davRoot+"/new-by-lock.txt", strings.NewReader(lockBody)), 201) // lock-null creates the file

	// --- Versions over DAV -------------------------------------------------------
	e.expect(e.do("PUT", davRoot+"/ver.txt", strings.NewReader("one")), 201)
	e.expect(e.do("PUT", davRoot+"/ver.txt", strings.NewReader("two2")), 204)
	fid := regexp.MustCompile(`<oc:fileid>(\d+)<`).FindStringSubmatch(e.propfind("/ver.txt", "0"))
	if fid == nil {
		t.Fatal("no fileid for ver.txt")
	}
	const vers = "/remote.php/dav/versions/admin/versions/"
	vList := e.expect(e.do("PROPFIND", vers+fid[1], nil, "Depth", "1"), http.StatusMultiStatus)
	vid := regexp.MustCompile(`/versions/` + fid[1] + `/(\d+)`).FindStringSubmatch(vList)
	if vid == nil {
		t.Fatalf("versions listing: %s", vList)
	}
	if got := e.expect(e.do("GET", vers+fid[1]+"/"+vid[1], nil), 200); got != "one" {
		t.Fatalf("old version body %q", got)
	}
	e.expect(e.do("PROPFIND", vers+"999999", nil, "Depth", "1"), 404)
	e.expect(e.do("MOVE", vers+fid[1]+"/"+vid[1], nil, dst, srv.URL+"/remote.php/dav/versions/admin/restore/"+vid[1]), 201)
	if got := e.expect(e.do("GET", davRoot+"/ver.txt", nil), 200); got != "one" {
		t.Fatalf("restored body %q", got)
	}

	// App password revoke on client logout.
	// --- Sharing API used by the desktop client's share dialog -------------------
	if !strings.Contains(caps, "files_sharing") {
		t.Fatal("files_sharing capability not advertised")
	}
	e.expect(e.do("MKCOL", davRoot+"/ocsshare", nil), 201)
	const shares = "/ocs/v2.php/apps/files_sharing/api/v1/shares"
	const ct = "Content-Type"
	res = e.do("POST", shares+"?format=json", strings.NewReader("path=/ocsshare&shareType=3&permissions=31&password=hunter22hunter"), "OCS-APIRequest", "true", ct, "application/x-www-form-urlencoded")
	created := e.expect(res, 200)
	if !strings.Contains(created, `"share_type":3`) || !strings.Contains(created, `"permissions":1`) || !strings.Contains(created, "/s/") {
		t.Fatalf("link share (must be read-only, with url): %s", created)
	}
	shareID := regexp.MustCompile(`"id":"(\d+)"`).FindStringSubmatch(created)[1]
	if l := e.expect(e.do("GET", shares+"?format=json&path=/ocsshare", nil, "OCS-APIRequest", "true"), 200); !strings.Contains(l, `"id":"`+shareID+`"`) {
		t.Fatalf("share not listed for its path: %s", l)
	}
	update := func(body string, code int) {
		e.expect(e.do("PUT", shares+"/"+shareID+"?format=json", strings.NewReader(body), "OCS-APIRequest", "true", ct, "application/x-www-form-urlencoded"), code)
	}
	update("expireDate=2099-01-02", 200)
	update("password=another-password", 400) // unsupported edits are refused and keep the expiry
	update("permissions=1", 400)
	if l := e.expect(e.do("GET", shares+"?format=json&path=/ocsshare", nil, "OCS-APIRequest", "true"), 200); !strings.Contains(l, "2099-01-02") {
		t.Fatalf("expiry lost: %s", l)
	}
	e.expect(e.do("POST", shares+"?format=json", strings.NewReader("path=/ocsshare&shareType=0&shareWith=admin"), "OCS-APIRequest", "true", ct, "application/x-www-form-urlencoded"), 400) // self-share
	e.expect(e.do("DELETE", shares+"/"+shareID+"?format=json", nil, "OCS-APIRequest", "true"), 200)
	if l := e.expect(e.do("GET", shares+"?format=json&path=/ocsshare", nil, "OCS-APIRequest", "true"), 200); strings.Contains(l, `"id":"`+shareID+`"`) {
		t.Fatal("share still listed after delete")
	}
	e.expect(e.do("GET", "/ocs/v2.php/apps/files_sharing/api/v1/sharees?format=json&search=zzz-nobody", nil, "OCS-APIRequest", "true"), 200)

	e.search()

	e.expect(e.do("DELETE", "/ocs/v2.php/core/apppassword", nil, "OCS-APIRequest", "true"), 200)
	e.expect(e.do("PROPFIND", davRoot+"/", bytes.NewReader(nil), "Depth", "0"), 401)
}

// search asks for files the way the Nextcloud desktop, Android and iOS apps do. The iOS app drops an entry that lacks
// any of its fields, so the test decodes them all.
func (e *env) search() {
	t := e.t
	t.Helper()
	e.expect(e.do("MKCOL", davRoot+"/Find%20me", nil), 201)
	for i, name := range []string{"Find%20me/a+b%20%26%20c.find.txt", "find1.txt", "find2.txt"} {
		e.expect(e.do("PUT", davRoot+"/"+name, strings.NewReader("x"), "X-OC-Mtime", strconv.Itoa(1_700_000_000-i)), 201)
	}
	const providers = "/ocs/v2.php/search/providers"
	var list struct {
		OCS struct{ Data []map[string]any }
	}
	if err := json.Unmarshal([]byte(e.expect(e.do("GET", providers+"?format=json", nil, "OCS-APIRequest", "true"), 200)), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.OCS.Data) != 1 || list.OCS.Data[0]["id"] != "files" || list.OCS.Data[0]["name"] != "Files" || list.OCS.Data[0]["order"] == nil {
		t.Fatalf("search providers: %v", list.OCS.Data)
	}
	type entry struct {
		Title, Subline, Icon, ThumbnailURL, ResourceURL *string
		Rounded                                         *bool
		Attributes                                      map[string]string
	}
	page := func(query string) (entries []entry, more bool, cursor *int) {
		t.Helper()
		var res struct {
			OCS struct {
				Data struct {
					Name        string
					IsPaginated *bool
					Cursor      *int
					Entries     []entry
				}
			}
		}
		body := e.expect(e.do("GET", providers+"/files/search?format=json&"+query, nil, "OCS-APIRequest", "true"), 200)
		if err := json.Unmarshal([]byte(body), &res); err != nil {
			t.Fatal(err)
		}
		d := res.OCS.Data
		if d.Name != "Files" || d.IsPaginated == nil || d.Entries == nil {
			t.Fatalf("search answer: %s", body)
		}
		for _, x := range d.Entries {
			if x.Title == nil || x.Subline == nil || x.Icon == nil || x.ThumbnailURL == nil || x.ResourceURL == nil || x.Rounded == nil {
				t.Fatalf("search entry lacks a field: %s", body)
			}
		}
		return d.Entries, *d.IsPaginated, d.Cursor
	}
	var paths []string
	for query := "term=FIND&limit=3"; ; {
		if len(paths) > 10 {
			t.Fatalf("the pages do not end: %q", paths)
		}
		entries, more, cursor := page(query)
		for _, x := range entries {
			paths = append(paths, x.Attributes["path"])
		}
		if !more {
			if cursor != nil {
				t.Fatalf("last page has a cursor: %d", *cursor)
			}
			break
		}
		query = "term=FIND&limit=3&cursor=" + strconv.Itoa(*cursor)
	}
	if want := []string{"/Find me", "/Find me/a+b & c.find.txt", "/find1.txt", "/find2.txt"}; !slices.Equal(paths, want) {
		t.Fatalf("search found %q, want %q", paths, want)
	}

	// The desktop client reads dir and scrollto from the link, and does not turn + into a space.
	entries, _, _ := page("term=" + url.QueryEscape("a+b & c"))
	link, err := url.Parse(*entries[0].ResourceURL)
	if err != nil {
		t.Fatal(err)
	}
	if q := link.Query(); strings.Contains(link.RawQuery, "+") || q.Get("dir") != "Find me" || q.Get("scrollto") != "a+b & c.find.txt" || !strings.HasPrefix(link.String(), e.url+"/?") {
		t.Fatalf("link of a file: %s", link)
	}
	if want := reFileID.FindStringSubmatch(e.propfind("/Find%20me/a+b%20%26%20c.find.txt", "0"))[1]; entries[0].Attributes["fileId"] != want || *entries[0].Subline != "in Find me" {
		t.Fatalf("entry of a file: %v, want id %s", entries[0].Attributes, want)
	}
	entries, _, _ = page("term=find%20me")
	if link, err = url.Parse(*entries[0].ResourceURL); err != nil || link.Query().Get("dir") != "Find me" || link.Query().Get("scrollto") != "." || *entries[0].Icon != "icon-folder" || *entries[0].Subline != "" {
		t.Fatalf("entry of a folder: %s %v %v", link, *entries[0].Icon, err)
	}
	entries, _, _ = page("term=find1")
	if link, err = url.Parse(*entries[0].ResourceURL); err != nil || link.Query().Get("dir") != "." || link.Query().Get("scrollto") != "find1.txt" {
		t.Fatalf("link of a file in the top folder: %s %v", link, err)
	}
	for _, query := range []string{"", "term=", "term=%20"} {
		e.expect(e.do("GET", providers+"/files/search?format=json&"+query, nil), 400)
	}
	for _, query := range []string{"term=x&limit=-1&cursor=-5", "term=x&limit=999999999999&cursor=9223372036854775807", "term=%00", "term=%ff"} {
		page(query)
	}
	e.expect(e.do("GET", providers+"/mail/search?term=x", nil), 404)
	stranger := *e
	stranger.pass = ""
	stranger.expect(stranger.do("GET", providers, nil), 401)
	stranger.expect(stranger.do("GET", providers+"/files/search?term=find", nil), 401)
}
