package web

import (
	"archive/zip"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"kaliumstorage/internal/dav"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

func (h *Handler) registerSearch(mux *http.ServeMux) { mux.HandleFunc("GET /search", h.searchPage) }

// Caps per archive request: a request cannot make the server read and compress an unbounded tree.
var (
	maxZipEntries       = 10000
	maxZipBytes   int64 = 8 << 30
)

// zipPage streams a zip of the named items of one folder (GET /zip?path=dir&n=a&n=b). Everything goes through vfs,
// so the user only gets what they may read.
// shortcut: items the user may not see are skipped silently, add an error list if that confuses users.
func (h *Handler) zipPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	dir := strings.Trim(path.Clean("/"+r.URL.Query().Get("path")), "/")
	names := r.URL.Query()["n"]
	if len(names) == 0 {
		http.Error(w, "nothing selected", http.StatusBadRequest)
		return
	}
	for _, n := range names {
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, `/\`) {
			http.Error(w, "bad name", http.StatusBadRequest)
			return
		}
		if _, err := h.FS.Stat(r.Context(), id.User, path.Join(dir, n)); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	label := "download"
	if len(names) == 1 {
		label = names[0]
	} else if dir != "" {
		label = path.Base(dir)
	}
	dav.SafeDownload(w, label+".zip")
	w.Header().Set("Content-Type", "application/zip")
	z := &zipper{zw: zip.NewWriter(w), h: h, r: r, u: id.User, dir: dir}
	for _, n := range names {
		if err := z.tree(n); err != nil {
			// Drop the connection: closing the writer would make a complete-looking archive with items missing.
			panic(http.ErrAbortHandler)
		}
	}
	z.zw.Close()
}

// zipSafeName refuses names made outside KaliumStorage (straight on a mount's disk or in its bucket) that an unzip tool
// could turn into another path: a backslash is a separator on Windows, and . and .. are not names.
func zipSafeName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, `\`)
}

// zipper walks one request's items. Items the user may not see are skipped; any other failure stops the walk.
type zipper struct {
	zw      *zip.Writer
	h       *Handler
	r       *http.Request
	u       *users.User
	dir     string
	entries int
	bytes   int64
}

func (z *zipper) tree(rel string) error {
	if err := z.r.Context().Err(); err != nil {
		return err
	}
	n, err := z.h.FS.Stat(z.r.Context(), z.u, path.Join(z.dir, rel))
	if errors.Is(err, files.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if z.entries++; z.entries > maxZipEntries {
		return errZipLimit
	}
	if n.Entry.IsDir {
		_, kids, err := z.h.FS.Children(z.r.Context(), z.u, path.Join(z.dir, rel))
		if err != nil {
			return err
		}
		if len(kids) == 0 {
			if _, err := z.zw.Create(rel + "/"); err != nil {
				return err
			}
		}
		for _, k := range kids {
			if !zipSafeName(path.Base(k.ViewPath)) {
				continue
			}
			if err := z.tree(path.Join(rel, path.Base(k.ViewPath))); err != nil {
				return err
			}
		}
		return nil
	}
	f, err := z.h.Files.Open(z.r.Context(), n.Entry.StorageID, n.Entry.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	fw, err := z.zw.CreateHeader(&zip.FileHeader{Name: rel, Method: zip.Deflate, Modified: time.Unix(n.Entry.MTime, 0).UTC()})
	if err != nil {
		return err
	}
	c, err := io.Copy(fw, io.LimitReader(f, maxZipBytes-z.bytes+1))
	z.bytes += c
	if err != nil {
		return err
	}
	if z.bytes > maxZipBytes {
		return errZipLimit
	}
	return nil
}

var errZipLimit = errors.New("archive limit reached")
