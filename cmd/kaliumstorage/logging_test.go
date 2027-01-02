package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kaliumstorage/internal/config"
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
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/s/private?token=secret", nil))
	slog.Debug("job")
	slog.Info("ready")
	slog.Warn("retry")
	slog.Error("failed")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Count(console.String(), "\n") != 2 || !strings.Contains(console.String(), "level=WARN msg=retry") ||
		!strings.Contains(console.String(), "level=ERROR msg=failed") {
		t.Fatalf("console: %s", &console)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 6 || lines[0] != "prior" || strings.Contains(string(data), "private") || strings.Contains(string(data), "secret") {
		t.Fatalf("file: %s", data)
	}
	for i, want := range []string{"TRACE", "DEBUG", "INFO", "WARN", "ERROR"} {
		var record struct {
			Level  string
			Status int
		}
		if err := json.Unmarshal([]byte(lines[i+1]), &record); err != nil || record.Level != want || (i == 0 && record.Status != 204) {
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
