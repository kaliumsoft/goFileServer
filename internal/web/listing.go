package web

import (
	"context"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

// pageSize is how many rows one folder page renders.
const pageSize = 200

// listing keeps the entries whose name contains q (lower case), sorts them (folders always first; key is name,
// size or mtime; desc reverses within each kind) and returns the requested page.
func listing(kids []*vfs.Node, q, key string, desc bool, page int) (rows []*vfs.Node, total, pages int) {
	out := make([]*vfs.Node, 0, len(kids))
	for _, k := range kids {
		if q == "" || strings.Contains(strings.ToLower(k.Entry.Name), q) {
			out = append(out, k)
		}
	}
	less := func(a, b *vfs.Node) bool {
		switch key {
		case "size":
			if a.Entry.Size != b.Entry.Size {
				return a.Entry.Size < b.Entry.Size
			}
		case "mtime":
			if a.Entry.MTime != b.Entry.MTime {
				return a.Entry.MTime < b.Entry.MTime
			}
		}
		return strings.ToLower(a.Entry.Name) < strings.ToLower(b.Entry.Name)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Entry.IsDir != b.Entry.IsDir {
			return a.Entry.IsDir
		}
		if desc {
			a, b = b, a
		}
		return less(a, b)
	})
	total = len(out)
	pages = max(1, (total+pageSize-1)/pageSize)
	page = min(max(page, 1), pages)
	lo, hi := (page-1)*pageSize, min(page*pageSize, total)
	return out[lo:hi], total, pages
}

// pageNumbers lists the pager's links: the first and last three pages and the current one with its neighbours.
// 0 marks a gap of two pages or more.
func pageNumbers(page, pages int) []int {
	show := func(n int) bool { return n <= 3 || n > pages-3 || n >= page-1 && n <= page+1 }
	var out []int
	for n := 1; n <= pages; n++ {
		switch {
		case show(n) || show(n-1) && show(n+1):
			out = append(out, n)
		case out[len(out)-1] != 0:
			out = append(out, 0)
		}
	}
	return out
}

// maxDeleteAll caps "delete all in this folder", so one request cannot queue an unbounded job.
const maxDeleteAll = 100000

// matchingPaths lists the view paths of dir's items whose name contains q. It stops one past maxDeleteAll, which
// the caller treats as too many.
func (h *Handler) matchingPaths(ctx context.Context, u *users.User, dir, q string) ([]string, error) {
	_, kids, err := h.FS.Children(ctx, u, dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, k := range kids {
		if q == "" || strings.Contains(strings.ToLower(k.Entry.Name), q) {
			out = append(out, k.ViewPath)
			if len(out) > maxDeleteAll {
				break
			}
		}
	}
	return out, nil
}

// listState is the folder page's filter, sort and page. listURL builds a link that keeps them.
type listState struct {
	Dir, Query, Sort string
	Desc             bool
	Page             int
}

func (h *Handler) listURL(s listState) string {
	v := url.Values{}
	if s.Dir != "" {
		v.Set("dir", s.Dir)
	}
	if s.Query != "" {
		v.Set("q", s.Query)
	}
	if s.Sort != "" {
		v.Set("sort", s.Sort)
	}
	if s.Desc {
		v.Set("desc", "1")
	}
	if s.Page > 1 {
		v.Set("page", strconv.Itoa(s.Page))
	}
	return h.basePath() + "/?" + v.Encode()
}
