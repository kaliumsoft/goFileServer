package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDataDirLock(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("base_url: http://localhost:8080\ndata_dir: "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := lockDataDir(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := lockDataDir(dir, false)
	if err != nil {
		t.Fatal("second server refused:", err)
	}
	second()
	for name, run := range map[string]func() error{
		"scan":         func() error { return scanCmd(cfg, nil, &bytes.Buffer{}) },
		"mount rescan": func() error { return mountCmd(cfg, []string{"rescan"}, &bytes.Buffer{}) },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "stop the server first") {
			t.Errorf("%s next to a server: %v", name, err)
		}
	}
	if err := mountCmd(cfg, []string{"list"}, &bytes.Buffer{}); err != nil {
		t.Error("mount list next to a server:", err)
	}
	server()
	offlineRun, err := lockDataDir(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer offlineRun()
	if _, err := lockDataDir(dir, false); err == nil {
		t.Error("server started during an offline command")
	}
}
