package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"ncclone/internal/config"
	"ncclone/internal/dbtest"
	"ncclone/internal/users"
	"ncclone/internal/web"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAvatar(t *testing.T) {
	var remote bytes.Buffer
	if err := png.Encode(&remote, image.NewRGBA(image.Rect(0, 0, 100, 100))); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var answer atomic.Int32
	answer.Store(404)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if answer.Load() == 302 {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		w.WriteHeader(int(answer.Load()))
		w.Write(remote.Bytes())
	}))
	defer fake.Close()
	old := web.GravatarClient.Transport
	defer func() { web.GravatarClient.Transport = old }()
	web.GravatarClient.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		// SHA-256 of admin@example.com
		if r.URL.Scheme != "https" || r.URL.Host != "gravatar.com" || r.URL.Query().Get("d") != "404" ||
			r.URL.Path != "/avatar/258d8dc916db8cea2cafb6c3cd0cb0246efe061421dbd83ec3a350428cabda4f" {
			t.Errorf("gravatar request %s", r.URL)
		}
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(fake.URL, "http://")
		return http.DefaultTransport.RoundTrip(r)
	})

	dir := t.TempDir()
	t.Setenv("NCCLONE_ADMIN_USER", "admin")
	t.Setenv("NCCLONE_ADMIN_PASSWORD", "correct-horse-battery")
	var h http.Handler
	d := dbtest.Open(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	defer srv.Close()
	ap, err := newServer(context.Background(), &config.Config{BaseURL: srv.URL, DataDir: dir}, d)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	h = ap.handler
	e := &env{t: t, url: srv.URL, user: "admin", pass: "correct-horse-battery", dataDir: dir}

	// Browser session.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", srv.URL+"/login", strings.NewReader(url.Values{"username": {"admin"}, "password": {e.pass}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	res, err := client.Do(req)
	if err != nil || len(res.Cookies()) == 0 {
		t.Fatal("sign in", err)
	}
	res.Body.Close()
	cookie := res.Cookies()[0]
	post := func(path, contentType string, body io.Reader, origin string) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+path, body)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Origin", origin)
		req.AddCookie(cookie)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	form := func(path, values string) *http.Response {
		return post(path, "application/x-www-form-urlencoded", strings.NewReader(values), srv.URL)
	}
	upload := func(file []byte, origin string) *http.Response {
		var body bytes.Buffer
		m := multipart.NewWriter(&body)
		part, _ := m.CreateFormFile("picture", "me.png")
		part.Write(file)
		m.Close()
		return post("/account/avatar", m.FormDataContentType(), &body, origin)
	}
	size := func(body string) int {
		cfg, err := png.DecodeConfig(strings.NewReader(body))
		if err != nil || cfg.Width != cfg.Height {
			t.Fatalf("not a square png: %dx%d %v", cfg.Width, cfg.Height, err)
		}
		return cfg.Width
	}
	const get = "/index.php/avatar/admin/64"

	e.expect(e.do("GET", get, nil), 404)
	e.expect(e.do("GET", "/index.php/avatar/nobody/64", nil), 404)
	anon := &env{t: t, url: srv.URL}
	anon.expect(anon.do("GET", get, nil), 401)

	// Gravatar is off: no email, then an email without opting in.
	e.expect(form("/account/avatar/gravatar", "gravatar=1"), 400)
	e.expect(form("/account/profile", "display_name=Admin&email=+Admin@Example.com"), 200)
	e.expect(e.do("GET", get, nil), 404)
	if calls.Load() != 0 {
		t.Fatal("request to gravatar without opting in")
	}

	// On: "none" and a picture are both cached, redirects are not followed.
	e.expect(form("/account/avatar/gravatar", "gravatar=1"), 200)
	e.expect(e.do("GET", get, nil), 404)
	e.expect(e.do("GET", get, nil), 404)
	if calls.Load() != 1 {
		t.Fatalf("none not cached: %d calls", calls.Load())
	}
	answer.Store(302)
	e.expect(form("/account/avatar/gravatar", "gravatar=1"), 200) // forgets the cache
	e.expect(e.do("GET", get, nil), 404)
	if calls.Load() != 2 {
		t.Fatalf("redirect followed: %d calls", calls.Load())
	}
	answer.Store(200)
	e.expect(form("/account/avatar/gravatar", "gravatar=1"), 200)
	for range 2 {
		if got := size(e.expect(e.do("GET", get, nil), 200)); got != 64 {
			t.Fatalf("gravatar size %d", got)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("picture not cached: %d calls", calls.Load())
	}

	// An upload wins, is cropped square and served in a few sizes.
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 900, 700))); err != nil {
		t.Fatal(err)
	}
	e.expect(upload(img.Bytes(), "http://evil.example"), 403)
	e.expect(upload(img.Bytes(), srv.URL), 200)
	for path, want := range map[string]int{get: 64, "/avatar/admin/1": 32, "/auth/avatar/ADMIN/100": 128,
		"/index.php/avatar/admin/9999": 512, "/remote.php/dav/avatars/admin/128.png": 128} {
		if got := size(e.expect(e.do("GET", path, nil), 200)); got != want {
			t.Fatalf("%s: %d, want %d", path, got, want)
		}
	}
	res = e.do("GET", get, nil)
	tag := res.Header.Get("ETag")
	e.expect(res, 200)
	e.expect(e.do("GET", get, nil, "If-None-Match", tag), 304)
	e.expect(e.do("GET", get, nil, "If-None-Match", strings.Trim(tag, `"`)), 304)

	// Refused: not an image, too many bytes (by file and by body), too many pixels.
	e.expect(upload([]byte("<svg/>"), srv.URL), 400)
	e.expect(upload(make([]byte, 5<<20+1), srv.URL), 413)
	e.expect(upload(make([]byte, 6<<20), srv.URL), 413)
	var huge bytes.Buffer
	if err := png.Encode(&huge, image.NewGray(image.Rect(0, 0, 4000, 3001))); err != nil {
		t.Fatal(err)
	}
	e.expect(upload(huge.Bytes(), srv.URL), 400)

	// Removing the upload brings Gravatar back; turning that off leaves nothing.
	e.expect(form("/account/avatar/remove", ""), 200)
	if size(e.expect(e.do("GET", "/avatar/admin/512", nil), 200)) != 100 {
		t.Fatal("expected the gravatar picture")
	}
	e.expect(form("/account/avatar/gravatar", ""), 200)
	e.expect(e.do("GET", get, nil), 404)

	// A disabled user's picture is not served.
	us := &users.Service{DB: d, Files: ap.files}
	bob, err := us.Create(context.Background(), "bob", "", "", "correct-horse-battery", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := us.SetPicture(context.Background(), bob.ID, remote.Bytes()); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("GET", "/avatar/bob/64", nil), 200)
	if err := us.Update(context.Background(), bob.ID, "", "", false, true, -1); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("GET", "/avatar/bob/64", nil), 404)
}
