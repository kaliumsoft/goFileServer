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

// SearchForm is how names are compared: in lower case, and with one form for letters like "é", which Macs store as two characters.
func SearchForm(name string) string { return norm.NFC.String(strings.ToLower(name)) }

// Search returns the files and folders in u's tree whose name contains term, newest first, without the first skip.
// more reports that others follow. It reads the index, not the disks: a change made behind the server's back is found
// after the next listing or scan of its folder.
func (s *Service) Search(ctx context.Context, u *users.User, term string, skip, limit int) (found []*Node, more bool, err error) {
	term = SearchForm(term)
	if term == "" || len(term) > 255 { // no name is longer
		return nil, false, nil
	}
	return s.find(ctx, u, term, func(p string, _ int64, _ bool) bool {
		return strings.Contains(SearchForm(path.Base(p)), term)
	}, skip, limit)
}

// Match is Search for any test keep makes of an item's view path, modification time and kind.
func (s *Service) Match(ctx context.Context, u *users.User, keep func(viewPath string, mtime int64, isDir bool) bool, skip, limit int) ([]*Node, bool, error) {
	return s.find(ctx, u, "", keep, skip, limit)
}

// find is the walk behind Search and Match. term only narrows the index read; keep decides.
func (s *Service) find(ctx context.Context, u *users.User, term string, keep func(string, int64, bool) bool, skip, limit int) (found []*Node, more bool, err error) {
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
		// add keeps a matching item, unless a deeper root covers its path. It returns false once this root has enough.
		add := func(viewPath string, mtime int64, isDir bool) bool {
			if !keep(viewPath, mtime, isDir) {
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
			if r.permissions&Read == 0 {
				continue
			}
			add(r.point, r.entry.MTime, r.entry.IsDir)
		}
		err := s.Files.Find(ctx, r.sid, r.physical, term, func(p string, mtime int64, isDir bool) bool {
			return hidden(p) || add(path.Join(r.point, strings.TrimPrefix(p[len(r.physical):], "/")), mtime, isDir)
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
