package web

import (
	"context"
	"encoding/json"
	"html"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/kv"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

type browserEnv struct {
	h      http.Handler
	web    *Handler
	users  *users.Service
	user   *users.User
	cookie *http.Cookie
	files  *files.Service
	prefix string
}

func browserServer(t *testing.T, prefix string) *browserEnv {
	t.Helper()
	dir := t.TempDir()
	d := dbtest.Open(t)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fs.Close)
	us := &users.Service{DB: d, Files: fs}
	u, err := us.Create(ctx, "alice", "Alice", "", "browser-password", false)
	if err != nil {
		t.Fatal(err)
	}
	store := kv.New(d)
	a := &auth.Auth{Users: us, KV: store, BaseURL: "http://example.test" + prefix}
	h := &Handler{Auth: a, KV: store, Files: fs, FS: vfs.New(fs, us), BaseURL: a.BaseURL}
	mux := http.NewServeMux()
	h.Register(mux)
	var handler http.Handler = mux
	if prefix != "" {
		handler = http.StripPrefix(prefix, mux)
	}
	w := httptest.NewRecorder()
	if err := a.StartSession(w, httptest.NewRequest("GET", "http://example.test/", nil), u); err != nil {
		t.Fatal(err)
	}
	return &browserEnv{h: handler, web: h, users: us, user: u, cookie: w.Result().Cookies()[0], files: fs, prefix: prefix}
}

func (e *browserEnv) request(method, path string, body io.Reader, session bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://example.test"+path, body)
	if session {
		r.AddCookie(e.cookie)
	}
	if method == "POST" {
		r.Header.Set("Origin", "http://example.test")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func TestBrowserListingNavigationAndIsolation(t *testing.T) {
	e := browserServer(t, "/cloud")
	ctx := context.Background()
	if _, err := e.files.Mkdir(ctx, e.user.HomeStorageID, "folder name"); err != nil {
		t.Fatal(err)
	}
	const filename = "notes & plans #1.txt"
	if _, _, err := e.files.Put(ctx, e.user.HomeStorageID, "folder name/"+filename, strings.NewReader("hello"), 5, 1700000000, ""); err != nil {
		t.Fatal(err)
	}
	bob, err := e.users.Create(ctx, "bob", "Bob", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.files.Put(ctx, bob.HomeStorageID, "bob-secret.txt", strings.NewReader("private"), 7, 0, ""); err != nil {
		t.Fatal(err)
	}
	root := e.request("GET", "/cloud/?user=bob", nil, true)
	if root.Code != http.StatusOK || strings.Contains(root.Body.String(), "bob-secret") {
		t.Fatalf("isolated root listing: status=%d body=%s", root.Code, root.Body)
	}
	if !strings.Contains(html.UnescapeString(root.Body.String()), `href="/cloud/?dir=folder+name"`) {
		t.Fatal("folder navigation lacks the public prefix or escaped folder query")
	}
	listing := e.request("GET", "/cloud/?dir=folder+name", nil, true)
	if listing.Code != http.StatusOK {
		t.Fatalf("folder listing: %d %s", listing.Code, listing.Body)
	}
	for _, want := range []string{
		"notes &amp; plans #1.txt", "5 B", "14 Nov 2023, 22:13",
		`data-dav-url="/cloud/remote.php/dav/files/alice/folder%20name/"`,
		`action="/cloud/logout"`, `src="/cloud/static/files.js"`, `aria-current="page">folder name`,
		`href="/cloud/remote.php/dav/files/alice/folder%20name/notes%20&amp;%20plans%20%231.txt"`,
	} {
		if !strings.Contains(listing.Body.String(), want) {
			t.Errorf("listing missing %q", want)
		}
	}
	for _, p := range []string{"../bob", "/folder name", "folder name/../other", `folder\name`} {
		w := e.request("GET", "/cloud/?dir="+url.QueryEscape(p), nil, true)
		if w.Code != http.StatusBadRequest {
			t.Errorf("unsafe folder %q: got %d", p, w.Code)
		}
	}
	for _, p := range []string{".kaliumstorage", "missing", "folder name/" + filename} {
		w := e.request("GET", "/cloud/?dir="+url.QueryEscape(p), nil, true)
		if w.Code != http.StatusNotFound {
			t.Errorf("unavailable folder %q: got %d", p, w.Code)
		}
	}
}

func TestBrowserRequiresCookieAndShowsEmptyState(t *testing.T) {
	e := browserServer(t, "")
	w := e.request("GET", "/?dir=private", nil, false)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login?next=%2F%3Fdir%3Dprivate" {
		t.Fatalf("anonymous redirect: %d %s", w.Code, w.Header().Get("Location"))
	}
	r := httptest.NewRequest("GET", "http://example.test/", nil)
	r.SetBasicAuth("alice", "browser-password")
	w = httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("Basic credentials unexpectedly opened browser session: %d", w.Code)
	}
	w = e.request("GET", "/", nil, true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Upload your first file") {
		t.Fatalf("empty listing: %d %s", w.Code, w.Body)
	}
}

func TestBrowserFilenamesAreEscaped(t *testing.T) {
	const name = `<img src=x onerror=alert(1)> & "quoted".txt`
	w := httptest.NewRecorder()
	render(w, http.StatusOK, "home.html", map[string]any{
		"User": &users.User{DisplayName: "Alice"}, "Crumbs": []breadcrumb{{Name: "Home", URL: "/", Current: true}},
		"Items": []fileItem{{Entry: &files.Entry{Name: name, ETag: "etag"}, URL: "/safe", DAVURL: "/safe"}}, "Pages": 1,
	})
	body := w.Body.String()
	if strings.Contains(body, name) || strings.Contains(body, "<img src=x") || !strings.Contains(body, template.HTMLEscapeString(name)) {
		t.Fatalf("unsafe rendered filename: %s", body)
	}
}

func TestBrowserPrefixLoginFormsAndFlow(t *testing.T) {
	e := browserServer(t, "/cloud")
	w := e.request("GET", "/cloud/login", nil, false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `action="/cloud/login"`) || !strings.Contains(w.Body.String(), `value="/cloud/"`) {
		t.Fatalf("prefixed login form: %d %s", w.Code, w.Body)
	}
	for _, next := range []string{"", "/", "https://evil.example/", "//evil.example/", `/\evil.example`, "/outside", "/cloud/../outside", "/cloud/%2e%2e/outside"} {
		form := url.Values{"username": {"alice"}, "password": {"browser-password"}, "next": {next}}
		w = e.request("POST", "/cloud/login", strings.NewReader(form.Encode()), false)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/cloud/" {
			t.Errorf("unsafe next %q: %d %q", next, w.Code, w.Header().Get("Location"))
		}
	}
	w = e.request("POST", "/cloud/index.php/login/v2", nil, false)
	var start struct {
		Login string
		Poll  struct{ Token, Endpoint string }
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &start) != nil || !strings.HasPrefix(start.Login, e.web.BaseURL+"/") {
		t.Fatalf("flow start: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("flow start headers: %v", w.Header())
	}
	flowPath := strings.TrimPrefix(start.Login, "http://example.test")
	w = e.request("GET", flowPath, nil, false)
	wantRedirect := "/cloud/login?" + url.Values{"next": {flowPath}}.Encode()
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != wantRedirect {
		t.Fatalf("flow redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
	w = e.request("GET", flowPath, nil, true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `action="/cloud/index.php/login/v2/grant"`) {
		t.Fatalf("grant form: %d %s", w.Code, w.Body)
	}
	token := flowPath[strings.LastIndex(flowPath, "/")+1:]
	w = e.request("POST", "/cloud/index.php/login/v2/grant", strings.NewReader(url.Values{"token": {token}}.Encode()), true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Account connected") {
		t.Fatalf("grant: %d %s", w.Code, w.Body)
	}
	poll := url.Values{"token": {start.Poll.Token}}.Encode()
	w = e.request("POST", strings.TrimPrefix(start.Poll.Endpoint, "http://example.test"), strings.NewReader(poll), false)
	var creds struct{ Server, LoginName, AppPassword string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &creds) != nil || creds.Server != e.web.BaseURL || creds.LoginName != "alice" || creds.AppPassword == "" {
		t.Fatalf("flow poll: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("flow poll headers: %v", w.Header())
	}
	w = e.request("POST", "/cloud/logout", nil, true)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/cloud/login" {
		t.Fatalf("logout redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
	w = e.request("GET", "/cloud/static/files.js", nil, false)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("static script: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
}

func TestLoginFlowStartIsLimitedAndStoresLittle(t *testing.T) {
	e := browserServer(t, "")
	start := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "http://example.test/index.php/login/v2", nil)
		r.Header.Set("User-Agent", strings.Repeat("a", 5000))
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w
	}
	var out struct{ Login string }
	w := start()
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("flow start: %d %s", w.Code, w.Body)
	}
	token := out.Login[strings.LastIndex(out.Login, "/")+1:]
	raw, err := e.web.KV.Get(context.Background(), "lf:"+token)
	if err != nil || len(raw) > 400 {
		t.Fatalf("stored flow is %d bytes (err %v): the User-Agent was not cut", len(raw), err)
	}
	var last int
	for i := 0; i < 30; i++ {
		last = start().Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("30 more starts from one address: last status %d, want 429", last)
	}
	if got := e.web.localNext("/" + strings.Repeat("a", 3000)); got != "/" {
		t.Fatalf("a 3000 byte next was kept (%d bytes)", len(got))
	}
}

func TestPagesSendSecurityHeaders(t *testing.T) {
	e := browserServer(t, "")
	w := e.request("GET", "/login", nil, false)
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("CSP = %q", csp)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("no nosniff on a page")
	}
	if strings.Contains(w.Body.String(), "<script>") {
		t.Fatal("an inline script would be blocked by the CSP")
	}
}

func TestMain(m *testing.M) { dbtest.Main(m) }
