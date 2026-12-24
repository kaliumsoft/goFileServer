package vfs

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"

	"ncclone/internal/files"
	"ncclone/internal/users"
)

// searchSlots lets two searches read the index at once, server-wide.
var searchSlots = make(chan struct{}, 2)

// searchForm is how names are compared: in lower case, and with one form for letters like "é", which Macs store as two characters.
func searchForm(name string) string { return norm.NFC.String(strings.ToLower(name)) }

// Search returns the files and folders in u's tree whose name contains term, newest first, without the first skip.
// more reports that others follow. It reads the index, not the disks: a change made behind the server's back is found
// after the next listing or scan of its folder.
func (s *Service) Search(ctx context.Context, u *users.User, term string, skip, limit int) (found []*Node, more bool, err error) {
	term = searchForm(term)
	if term == "" || len(term) > 255 { // no name is longer
		return nil, false, nil
	}
	select {
	case searchSlots <- struct{}{}:
		defer func() { <-searchSlots }()
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	if u, err = s.principal(ctx, u); err != nil {
		return nil, false, err
	}
	// A missing disk must not hide what the other ones hold.
	roots, err := s.roots(WithMountWarnings(ctx, func(MountWarning) {}), u)
	if err != nil {
		return nil, false, err
	}
	type match struct {
		viewPath string
		mtime    int64
	}
	var matches []match
	for i := -1; i < len(roots); i++ { // -1 is the home
		r, inRoot := root{sid: u.HomeStorageID}, 0
		// add keeps a matching name, unless a deeper root covers its path. It returns false once this root has enough.
		add := func(viewPath string, mtime int64) bool {
			if !strings.Contains(searchForm(path.Base(viewPath)), term) {
				return true
			}
			for j, other := range roots {
				if beneath(viewPath, other.point) {
					if j != i {
						return true
					}
					break
				}
			}
			matches = append(matches, match{viewPath, mtime})
			inRoot++
			return inRoot <= skip+limit
		}
		if i >= 0 {
			r = roots[i]
			// SLM volumes hold copies and moved files. Administrators can open them, but nobody searches them.
			var slm int
			if err := s.Files.DB.QueryRow(ctx, `SELECT COUNT(*) FROM storages WHERE id = ? AND slm_only`, r.sid).Scan(&slm); err != nil {
				return nil, false, err
			}
			if slm > 0 || r.permissions&Read == 0 {
				continue
			}
			add(r.point, r.entry.MTime)
		}
		err := s.Files.Find(ctx, r.sid, r.physical, term, func(p string, mtime int64) bool {
			return hidden(p) || add(path.Join(r.point, strings.TrimPrefix(p[len(r.physical):], "/")), mtime)
		})
		if err != nil {
			return nil, false, err
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].mtime != matches[j].mtime {
			return matches[i].mtime > matches[j].mtime
		}
		return matches[i].viewPath < matches[j].viewPath
	})
	matches = matches[min(skip, len(matches)):]
	if more = len(matches) > limit; more {
		matches = matches[:limit]
	}
	for _, m := range matches {
		n, err := s.statWithRoots(ctx, u, m.viewPath, roots)
		if errors.Is(err, files.ErrNotExist) {
			continue // deleted meanwhile
		}
		if err != nil {
			return nil, false, err
		}
		found = append(found, n)
	}
	return found, more, nil
}
