package main

import (
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"ncclone/internal/dav"
)

// Top-level paths the server already serves: files_path cannot take one of them.
var reservedPaths = []string{"account", "activity", "admin", "api", "auth", "avatar", "favorites", "healthz", "info", "jobs", "login",
	"logout", "notifications", "ocs", "s", "search", "shares", "static", "status", "thumb", "trash", "versions", "zip"}

var aliasName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// filesAlias is the name that stands for remote.php: files_path, or "files" when that is unset or unusable.
func filesAlias(name string) string {
	name = strings.Trim(name, "/")
	if name == "" {
		return "files"
	}
	if !aliasName.MatchString(name) || slices.Contains(reservedPaths, name) {
		slog.Warn(`files_path is not usable, using "files"`, "files_path", name)
		return "files"
	}
	return name
}

// aliases serves /auth/… as /index.php/… and /<files>/… as /remote.php/…, before anything looks at the path, so sign-in
// checks and body limits are the same for both. The Nextcloud paths stay.
func aliases(files string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for alias, legacy := range map[string]string{"/auth/": "/index.php/", "/" + files + "/": "/remote.php/"} {
			rest, ok := strings.CutPrefix(r.URL.Path, alias)
			if !ok {
				continue
			}
			ctx := r.Context()
			if legacy == "/remote.php/" {
				ctx = dav.WithAlias(ctx, files)
			}
			r = r.Clone(ctx)
			r.URL.Path, r.URL.RawPath = legacy+rest, ""
			break
		}
		h.ServeHTTP(w, r)
	})
}
