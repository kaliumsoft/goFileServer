package main

import (
	"encoding/json"
	"fmt"
	"net/http"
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

// versionText is what ncclone -version prints.
func versionText() string {
	v, c := buildInfo()
	return fmt.Sprintf("ncclone\nVersion: %s\nCommit: %s\nBuilt (UTC): %s\nGo and platform: %s %s/%s\n",
		v, c, buildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

// versionHandler tells our own sync client what really runs here. Nextcloud clients see only the advertised Nextcloud version.
// The caller must require sign-in: strangers must not learn the version.
func versionHandler(v string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]string{"product": "goFileServer", "version": v})
	}
}
