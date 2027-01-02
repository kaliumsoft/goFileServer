package vfs

import (
	"context"
	"errors"
	"path"
	"strings"

	"kaliumstorage/internal/files"
)

// userVar in a mount's local folder or S3 prefix gives every user in the mount's scope their own folder. The part
// before it is the storage, shared by all of them; the rest is the mount's subpath, filled in per user.
const userVar = "{username}"

// splitUserPath cuts a slash path before the first element holding userVar.
func splitUserPath(p string) (base, sub string) {
	i := strings.Index(p, userVar)
	if i < 0 {
		return p, ""
	}
	j := strings.LastIndexByte(p[:i], '/')
	if j < 0 {
		return "", p
	}
	return p[:j], p[j+1:]
}

// validSubpath rejects a per-user subpath on an SLM-only mount, which no user sees, or one that leaves the storage.
func validSubpath(sub string, slmOnly bool) bool {
	return sub == "" || !slmOnly && validPath(sub) && !hidden(sub)
}

// makeUserFolder indexes a user's folder, creating it the first time it is needed. Existing contents are not read here.
func (s *Service) makeUserFolder(ctx context.Context, sid int64, p string) error {
	if _, err := s.Files.EnsureFolder(ctx, sid, p); !errors.Is(err, files.ErrNotExist) {
		return err
	}
	if dir := path.Dir(p); dir != "." {
		if err := s.makeUserFolder(ctx, sid, dir); err != nil {
			return err
		}
	}
	if _, err := s.Files.Mkdir(ctx, sid, p); err != nil && !errors.Is(err, files.ErrExist) {
		return err
	}
	_, err := s.Files.EnsureFolder(ctx, sid, p)
	return err
}
