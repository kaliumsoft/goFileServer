package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ncclone/internal/config"
	"ncclone/internal/dbtest"
	"ncclone/internal/users"
)

func TestServerLogging(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.log")
	if err := os.WriteFile(path, []byte("prior\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`base_url: http://localhost
logging:
  console: {format: text, level: warn}
  file: {format: json, level: trace, path: '`+path+`'}
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var console bytes.Buffer
	logger, f, err := serverLogger(cfg.Logging, &console)
	if err != nil {
		t.Fatal(err)
	}
	previous := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(previous)
	h := logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), testAddr, "")
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/s/private?token=secret", nil))
	slog.Log(t.Context(), levelTrace, "detail")
	slog.Debug("job")
	slog.Info("ready")
	slog.Warn("retry")
	slog.Error("failed")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Count(console.String(), "\n") != 2 || !strings.Contains(console.String(), "type=app time=") || !strings.Contains(console.String(), "level=WARN msg=retry") ||
		!strings.Contains(console.String(), "\ntype=error time=") || !strings.Contains(console.String(), "level=ERROR msg=failed") {
		t.Fatalf("console: %s", &console)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 7 || lines[0] != "prior" || strings.Contains(string(data), "private") || strings.Contains(string(data), "secret") {
		t.Fatalf("file: %s", data)
	}
	for i, want := range []string{"INFO access", "TRACE app", "DEBUG app", "INFO app", "WARN app", "ERROR error"} {
		var record struct {
			Level, Type string
			Status      int
		}
		if err := json.Unmarshal([]byte(lines[i+1]), &record); err != nil || record.Level+" "+record.Type != want || (i == 0 && record.Status != 204) {
			t.Fatalf("want %s, got %s", want, lines[i+1])
		}
	}
}

func TestServerLogOutputs(t *testing.T) {
	var cfg config.Logging
	var console bytes.Buffer
	cfg.Console.Enabled = true
	cfg.Console.Format = "json"
	logger, file, err := serverLogger(cfg, &console)
	if err != nil || file != nil {
		t.Fatalf("console only: %v, %v", file, err)
	}
	logger.Debug("hidden")
	logger.Info("ready")
	if !json.Valid(console.Bytes()) || !strings.Contains(console.String(), `"level":"INFO"`) {
		t.Fatal(console.String())
	}
	console.Reset()
	cfg.Console.Enabled = false
	cfg.File.Path = filepath.Join(t.TempDir(), "server.log")
	cfg.File.Level = "trace"
	logger, file, err = serverLogger(cfg, &console)
	if err != nil {
		t.Fatal(err)
	}
	logger.Log(t.Context(), levelTrace, "request")
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cfg.File.Path)
	if err != nil || !bytes.Contains(data, []byte("level=TRACE msg=request")) || console.Len() != 0 {
		t.Fatalf("file only: %s %v, console: %s", data, err, &console)
	}
	logger.Error("write to closed file")
	if !json.Valid(console.Bytes()) || !strings.Contains(console.String(), "log file write failed") {
		t.Fatal("silent write failure")
	}
}

func TestInvalidServerLogging(t *testing.T) {
	check := func(cfg config.Logging, want string) {
		t.Helper()
		if _, _, err := serverLogger(cfg, os.Stderr); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	var cfg config.Logging
	check(cfg, "enable console")
	cfg.File.Path = t.TempDir()
	check(cfg, "logging.file.path")
	cfg.File.Path = ""
	cfg.Console.Enabled = true
	cfg.Console.Format = "xml"
	check(cfg, "logging.console")
	cfg.Console.Format = "text"
	cfg.File.Level = "verbose"
	check(cfg, "logging.file")
}

func TestServerLogThresholds(t *testing.T) {
	for name, min := range map[string]slog.Level{
		"trace": levelTrace, "debug": slog.LevelDebug, "debugf": slog.LevelDebug,
		"": slog.LevelInfo, "info": slog.LevelInfo, "warn": slog.LevelWarn, "ERROR": slog.LevelError,
	} {
		opts, err := logOptions("text", name)
		if err != nil || opts.Level.Level() != min {
			t.Errorf("level %q: got %v, %v", name, opts, err)
		}
	}
}

func testAddr(*http.Request) string { return "192.0.2.7" }

// captureLogs returns a function that yields the JSON records logged since its last call.
func captureLogs(t *testing.T, types ...string) func() []map[string]any {
	t.Helper()
	var cfg config.Logging
	cfg.Console.Enabled, cfg.Console.Format, cfg.Console.Types = true, "json", types
	var out bytes.Buffer
	logger, _, err := serverLogger(cfg, &out)
	if err != nil {
		t.Fatal(err)
	}
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() (recs []map[string]any) {
		for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			if l == "" {
				continue
			}
			var m map[string]any
			if !strings.HasPrefix(l, `{"type":"`) || json.Unmarshal([]byte(l), &m) != nil {
				t.Fatalf("bad line: %s", l)
			}
			recs = append(recs, m)
		}
		out.Reset()
		return recs
	}
}

func TestAccessLog(t *testing.T) {
	logs := captureLogs(t)
	do := func(h http.HandlerFunc, target string) {
		defer func() { recover() }()
		logRequests(h, testAddr, "/cloud").ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", target, nil))
	}
	do(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hello")) }, "/cloud/a%20b.txt?token=secret")
	got := logs()
	if len(got) != 1 || got[0]["type"] != "access" || got[0]["ip"] != "192.0.2.7" || got[0]["method"] != "GET" || got[0]["path"] != "/cloud/a b.txt" ||
		got[0]["status"] != 200.0 || got[0]["bytes"] != 5.0 || got[0]["req"] == "" || got[0]["dur_ms"] == nil || got[0]["msg"] != nil {
		t.Fatalf("%v", got)
	}
	// A failed request has an access line and an error line, and the cause shares their request ID.
	do(func(w http.ResponseWriter, r *http.Request) {
		slog.WarnContext(r.Context(), "disk gone")
		w.WriteHeader(500)
	}, "/cloud/x")
	got = logs()
	if len(got) != 3 || got[0]["type"] != "app" || got[1]["type"] != "access" || got[2]["type"] != "error" || got[1]["level"] != "INFO" ||
		got[0]["req"] != got[1]["req"] || got[1]["req"] != got[2]["req"] {
		t.Fatalf("%v", got)
	}
	do(func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }, "/cloud/zip")
	if got = logs(); len(got) != 1 || got[0]["aborted"] != true {
		t.Fatalf("aborted: %v", got)
	}
}

func TestLogPathHidesTokens(t *testing.T) {
	for in, want := range map[string]string{
		"/cloud/s/tok":                          "/cloud/s/***",
		"/cloud/s/tok/dir/a.txt":                "/cloud/s/***/dir/a.txt",
		"/s/tok":                                "/s/***",
		"//cloud//s//tok":                       "/cloud/s/***",
		"/cloud/x/../s/tok":                     "/cloud/s/***",
		"/cloud/index.php/login/v2/flow/tok":    "/cloud/index.php/login/v2/flow/***",
		"/cloud/remote.php/dav/files/al/s/keep": "/cloud/remote.php/dav/files/al/s/keep",
	} {
		if got := logPath(in, "/cloud"); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestLogTypesPerOutput(t *testing.T) {
	logs := captureLogs(t, "error", "auth")
	slog.Info("hidden")
	slog.Error("shown")
	if got := logs(); len(got) != 1 || got[0]["type"] != "error" {
		t.Fatalf("%v", got)
	}
	var cfg config.Logging
	cfg.Console.Enabled, cfg.Console.Types = true, []string{"web"}
	if _, _, err := serverLogger(cfg, os.Stderr); err == nil || !strings.Contains(err.Error(), `logging.console: types: unknown type "web"`) {
		t.Fatal(err)
	}
	// Even a console without the error type reports a failing log file.
	var console bytes.Buffer
	cfg.Console.Types, cfg.File.Path = []string{"access"}, filepath.Join(t.TempDir(), "l")
	logger, f, err := serverLogger(cfg, &console)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	logger.Info("x")
	if !strings.Contains(console.String(), "log file write failed") {
		t.Fatal("silent write failure")
	}
}

// The real server: sign-ins, sign-out, bad links and the user of a request, without any password or token.
func TestAuthLog(t *testing.T) {
	logs := captureLogs(t)
	d := dbtest.Open(t)
	ap, err := newServer(t.Context(), &config.Config{BaseURL: "http://files.example.test/cloud", DataDir: t.TempDir()}, d)
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	if _, err := (&users.Service{DB: d, Files: ap.files}).Create(t.Context(), "alice", "", "", "correct-horse-battery", false); err != nil {
		t.Fatal(err)
	}
	logs()
	h := logRequests(ap.handler, ap.clientAddr, ap.basePath)
	send := func(r *http.Request) *httptest.ResponseRecorder {
		r.RemoteAddr = "[2001:db8::7]:4000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	form := func(target, body string) *http.Request {
		r := httptest.NewRequest("POST", target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", "http://files.example.test")
		return r
	}
	check := func(what, msg, user string, status float64) {
		t.Helper()
		got := logs()
		var auth, access map[string]any
		for _, l := range got {
			switch l["type"] {
			case "auth":
				auth = l
			case "access":
				access = l
			}
			if s := fmt.Sprint(l); strings.Contains(s, "horse") || strings.Contains(s, "sekret") {
				t.Fatalf("%s: secret in the log: %s", what, s)
			}
		}
		u, _ := auth["user"].(string)
		if auth["msg"] != msg || u != user || auth["ip"] != "2001:db8::7" || access["status"] != status || auth["req"] != access["req"] {
			t.Fatalf("%s: %v", what, got)
		}
	}
	send(form("/cloud/login", "username=alice&password=wrong-horse"))
	check("wrong password", "sign-in failed", "alice", 401)
	w := send(form("/cloud/login", "username=alice&password=correct-horse-battery"))
	check("sign-in", "signed in", "alice", 303)
	out := form("/cloud/logout", "")
	for _, c := range w.Result().Cookies() {
		out.AddCookie(c)
	}
	send(out)
	check("sign-out", "signed out", "alice", 303)
	send(httptest.NewRequest("GET", "/cloud/s/sekret", nil))
	check("bad link", "public link refused", "", 200)

	dav := httptest.NewRequest("PROPFIND", "/cloud/remote.php/dav/files/alice/", nil)
	dav.SetBasicAuth("alice", "correct-horse-battery")
	send(dav)
	if got := logs(); len(got) != 1 || got[0]["user"] != "alice" || got[0]["status"] != 207.0 {
		t.Fatalf("webdav: %v", got)
	}
}
