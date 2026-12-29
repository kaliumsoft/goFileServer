package dav

import (
	"context"
	"strings"
)

type aliasKey struct{}

// WithAlias marks a request that used name in place of remote.php, so the answer uses that name too.
func WithAlias(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, aliasKey{}, name)
}

// public is a URL prefix (/remote.php/…) as this request's client knows it.
func public(ctx context.Context, prefix string) string {
	name, _ := ctx.Value(aliasKey{}).(string)
	if rest, ok := strings.CutPrefix(prefix, "/remote.php/"); ok && name != "" {
		return "/" + name + "/" + rest
	}
	return prefix
}

// internal is a path a client sent in a header, in its remote.php form.
func (h *Handler) internal(p string) (string, bool) {
	p, ok := strings.CutPrefix(p, h.BasePath)
	if h.FilesPath != "" {
		if rest, aliased := strings.CutPrefix(p, "/"+h.FilesPath+"/"); aliased {
			p = "/remote.php/" + rest
		}
	}
	return p, ok
}
