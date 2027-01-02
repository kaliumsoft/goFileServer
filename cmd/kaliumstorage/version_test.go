package main

import (
	"runtime"
	"testing"
)

func TestVersionText(t *testing.T) {
	oldV, oldC, oldD := version, commit, buildDate
	defer func() { version, commit, buildDate = oldV, oldC, oldD }()
	version, commit, buildDate = "1.2.3", "abcde42", "2026-12-26T12:00:00Z"
	want := "kaliumstorage\nVersion: 1.2.3\nCommit: abcde42\nBuilt (UTC): 2026-12-26T12:00:00Z\nGo and platform: " +
		runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH + "\n"
	if got := versionText(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
