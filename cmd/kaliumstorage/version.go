package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// version and commit are set at link time (Dockerfile and Release workflow). A plain go build from a checkout
// has no link-time values, so commit falls back to the VCS revision Go records in the binary.
var (
	version   = "dev"
	commit    = ""
	buildDate = "unknown"
)

// buildInfo returns the version and commit this binary was built from, for the startup log.
func buildInfo() (string, string) {
	if commit == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" {
					commit = s.Value
				}
			}
		}
	}
	if commit == "" {
		commit = "unknown"
	}
	return version, commit
}

// versionText is what kaliumstorage -version prints.
func versionText() string {
	v, c := buildInfo()
	return fmt.Sprintf("kaliumstorage\nVersion: %s\nCommit: %s\nBuilt (UTC): %s\nGo and platform: %s %s/%s\n",
		v, c, buildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}
