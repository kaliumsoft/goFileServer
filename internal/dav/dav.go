// Package dav serves WebDAV the way the Nextcloud desktop client expects it:
// /remote.php/dav/files/{user}/…, /remote.php/webdav/… and chunked upload v2 under /remote.php/dav/uploads/{user}/….
package dav

import (
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"ncclone/internal/auth"
	"ncclone/internal/files"
	"ncclone/internal/telemetry"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

type Handler struct {
	Files      *files.Service
	FS         *vfs.Service // authorization + mounts/shares view; all user-facing operations go through it
	BasePath   string       // path part of base_url, "" when served at the root
	FilesPath  string       // other name of remote.php in URLs, "" = none
	UploadDir  string       // staging area for chunked uploads
	MaxChunk   int64        // bytes allowed in one chunk, 0 = default
	MaxStaged  int64        // bytes of unfinished uploads per user, 0 = default
	stagedMu   sync.Mutex
	stagedHeld map[string]int64       // staging bytes reserved by PUTs in flight, per user's staging root
	stagedUse  map[string]stagedUsage // cached staging totals per user's root (uploads.go)
}

var conditionsNone = vfs.Conditions{}

// target is a resolved request path in the user's view.
type target struct {
	prefix string // URL prefix up to the user's root, e.g. /remote.php/dav/files/alice
	path   string // path in the user's view, "" = root, no leading slash
}

const (
	rootPath      = "/remote.php/dav/"
	filesPrefix   = "/remote.php/dav/files/"
	uploadsPrefix = "/remote.php/dav/uploads/"
	legacyPrefix  = "/remote.php/webdav"
)

// validSegment rejects names that would escape a folder or that a sync client can't represent.
func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && len(s) <= 255 && !strings.ContainsAny(s, "/\\\x00")
}

// cleanPath turns "a//b/" into "a/b". ok is false for invalid segments.
func cleanPath(p string) (string, bool) {
	var segs []string
	for _, s := range strings.Split(p, "/") {
		if s == "" {
			continue
		}
		if !validSegment(s) {
			return "", false
		}
		segs = append(segs, s)
	}
	return strings.Join(segs, "/"), true
}

// parse maps a URL path (base path already stripped) to the authenticated user's view.
func parse(u *users.User, urlPath string) (target, bool) {
	var prefix, rest string
	switch {
	case urlPath == legacyPrefix || strings.HasPrefix(urlPath, legacyPrefix+"/"):
		prefix, rest = legacyPrefix, urlPath[len(legacyPrefix):]
	case strings.HasPrefix(urlPath, filesPrefix):
		name, r, _ := strings.Cut(urlPath[len(filesPrefix):], "/")
		if !strings.EqualFold(name, u.Username) {
			return target{}, false
		}
		prefix, rest = filesPrefix+u.Username, r
	default:
		return target{}, false
	}
	p, ok := cleanPath(rest)
	return target{prefix: prefix, path: p}, ok
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The lock tokens this request presents travel with its context, so the vfs writes below honour them.
	r = r.WithContext(vfs.WithHeldLocks(r.Context(), heldTokens(r)))
	u := auth.From(r.Context()).User
	if r.Header.Get("If") != "" && !h.ifHolds(r, u) {
		http.Error(w, "precondition failed", http.StatusPreconditionFailed)
		return
	}
	if strings.HasPrefix(r.URL.Path, uploadsPrefix) {
		h.uploads(w, r, u)
		return
	}
	if strings.HasPrefix(r.URL.Path, trashbinPrefix) {
		h.trashbin(w, r, u)
		return
	}
	if strings.HasPrefix(r.URL.Path, versionsPrefix) {
		h.versions(w, r, u)
		return
	}
	if r.URL.Path == rootPath {
		switch r.Method {
		case http.MethodOptions:
			w.Header().Set("DAV", "1, 2, 3")
			// The Android app searches only when this lists SEARCH.
			w.Header().Set("Allow", "OPTIONS, PROPFIND, SEARCH")
			return
		case "PROPFIND":
			h.rootPropfind(w, r, u)
			return
		case "SEARCH":
			h.search(w, r, u)
			return
		}
	}
	t, ok := parse(u, r.URL.Path)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	t.prefix = public(r.Context(), t.prefix)
	switch r.Method {
	case http.MethodOptions:
		w.Header().Set("DAV", "1, 2, 3")
		w.Header().Set("MS-Author-Via", "DAV")
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PUT, DELETE, PROPFIND, PROPPATCH, MKCOL, MOVE, COPY, LOCK, UNLOCK")
	case "PROPFIND":
		h.propfind(w, r, u, t)
	case "PROPPATCH":
		if h.writable(w, r, u, t.path) {
			h.proppatch(w, r, u, t)
		}
	case http.MethodGet, http.MethodHead:
		h.get(w, r, u, t)
	case "LOCK":
		h.lock(w, r, u, t)
	case "UNLOCK":
		h.unlock(w, r, u, t)
	case http.MethodPut:
		if h.writable(w, r, u, t.path) {
			h.put(w, r, u, t)
		}
	case "MKCOL":
		if h.writable(w, r, u, t.path) {
			h.mkcol(w, r, u, t)
		}
	case http.MethodDelete:
		if h.writable(w, r, u, t.path) {
			h.delete(w, r, u, t)
		}
	case "MOVE", "COPY":
		dst, _ := h.destination(r, u)
		if h.writable(w, r, u, dst) && (r.Method == "COPY" || h.writable(w, r, u, t.path)) {
			h.moveCopy(w, r, u, t)
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// fail maps service errors to WebDAV status codes.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, files.ErrNotExist), errors.Is(err, files.ErrNotDir):
		code = http.StatusConflict // parent missing (callers handle a missing target themselves)
	case errors.Is(err, files.ErrExist), errors.Is(err, vfs.ErrPrecondition):
		code = http.StatusPreconditionFailed
	case errors.Is(err, vfs.ErrForbidden):
		code = http.StatusForbidden
	case errors.Is(err, vfs.ErrQuota):
		code = http.StatusInsufficientStorage
	case errors.Is(err, vfs.ErrLocked):
		code = http.StatusLocked
	case errors.Is(err, vfs.ErrConflict):
		code = http.StatusConflict
	case errors.Is(err, files.ErrIsDir):
		code = http.StatusMethodNotAllowed
	case errors.Is(err, files.ErrInvalid):
		code = http.StatusForbidden
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, vfs.ErrChecksum):
		code = http.StatusBadRequest
	case errors.Is(err, files.ErrTierUnavailable):
		code = http.StatusLocked // one file only: clients take a 5xx as a whole-server outage
	}
	if code == http.StatusInternalServerError || errors.Is(err, files.ErrTierUnavailable) {
		slog.Log(r.Context(), telemetry.RequestErrorLevel(r.Context(), err), "dav", "method", r.Method, "err", err)
	}
	msg := http.StatusText(code)
	if m := files.UserMessage(err); m != "" && code == http.StatusForbidden { // fixed texts only, never a joined system error
		msg = m
	}
	http.Error(w, msg, code)
}

func (h *Handler) lookup(w http.ResponseWriter, r *http.Request, u *users.User, p string) *vfs.Node {
	n, err := h.FS.Stat(r.Context(), u, p)
	if errors.Is(err, files.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return nil
	}
	if err != nil {
		fail(w, r, err)
		return nil
	}
	return n
}

func quote(etag string) string { return `"` + etag + `"` }

// conditions reads If-Match / If-None-Match; vfs checks them under its lock.
func conditions(r *http.Request) vfs.Conditions {
	return vfs.Conditions{IfMatch: r.Header.Get("If-Match"), IfNoneMatch: r.Header.Get("If-None-Match")}
}

func (h *Handler) fileHeaders(w http.ResponseWriter, e *files.Entry) {
	w.Header().Set("OC-FileId", h.Files.OCID(e.ID))
	w.Header().Set("OC-ETag", quote(e.ETag))
	w.Header().Set("ETag", quote(e.ETag))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	n := h.lookup(w, r, u, t.path)
	if n == nil {
		return
	}
	e := n.Entry
	if e.IsDir {
		// The Android app checks a new account with HEAD on its root and starts sign-in again if that fails.
		if r.Method == http.MethodHead {
			return
		}
		http.Error(w, "is a folder", http.StatusMethodNotAllowed)
		return
	}
	f, err := h.Files.Open(r.Context(), e.StorageID, e.Path)
	if err != nil {
		fail(w, r, err)
		return
	}
	defer f.Close()
	h.fileHeaders(w, e)
	if e.Checksum != "" {
		w.Header().Set("OC-Checksum", e.Checksum)
	}
	SafeDownload(w, e.Name)
	http.ServeContent(w, r, e.Name, time.Unix(e.MTime, 0), f)
}

func contentType(name string) string {
	if t := mime.TypeByExtension(path.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}

// mtimeHeader parses X-OC-MTime (unix seconds, sometimes sent with a fraction).
func mtimeHeader(r *http.Request) int64 {
	f, err := strconv.ParseFloat(r.Header.Get("X-OC-MTime"), 64)
	if err != nil || !(f > 0 && f < 1<<40) { // NaN fails both comparisons
		return 0
	}
	return int64(f)
}

// store writes body to p and sends the response the client expects after an upload. Reports success.
func (h *Handler) store(w http.ResponseWriter, r *http.Request, u *users.User, p string, body io.Reader, size int64) bool {
	if p == "" {
		http.Error(w, "cannot write the root", http.StatusForbidden)
		return false
	}
	cond := conditions(r)
	if r.Method == "MOVE" && r.Header.Get("Overwrite") == "F" {
		cond.IfNoneMatch = "*"
	}
	mtime := mtimeHeader(r)
	n, created, err := h.FS.Put(r.Context(), u, p, body, size, mtime, r.Header.Get("OC-Checksum"), cond)
	if err != nil {
		fail(w, r, err)
		return false
	}
	h.fileHeaders(w, n.Entry)
	if mtime != 0 {
		w.Header().Set("X-OC-MTime", "accepted")
	}
	if created {
		w.WriteHeader(http.StatusCreated)
	} else {
		w.WriteHeader(http.StatusNoContent)
	}
	return true
}

func (h *Handler) put(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	h.store(w, r, u, t.path, r.Body, r.ContentLength)
}

func (h *Handler) mkcol(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	if r.ContentLength > 0 {
		http.Error(w, "MKCOL body not supported", http.StatusUnsupportedMediaType)
		return
	}
	if t.path == "" {
		http.Error(w, "exists", http.StatusMethodNotAllowed)
		return
	}
	n, err := h.FS.Mkdir(r.Context(), u, t.path)
	if errors.Is(err, files.ErrExist) {
		http.Error(w, "exists", http.StatusMethodNotAllowed)
		return
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	h.fileHeaders(w, n.Entry)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	if h.lookup(w, r, u, t.path) == nil {
		return
	}
	if err := h.FS.Delete(r.Context(), u, t.path, conditions(r)); err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// destination parses the Destination header into a path in the same user's view.
func (h *Handler) destination(r *http.Request, u *users.User) (string, bool) {
	d, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || d.Path == "" {
		return "", false
	}
	p, ok := h.internal(d.Path)
	if !ok {
		return "", false
	}
	t, ok := parse(u, p)
	return t.path, ok && t.path != ""
}

func (h *Handler) moveCopy(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	dst, ok := h.destination(r, u)
	if !ok {
		http.Error(w, "bad destination", http.StatusBadRequest)
		return
	}
	src := h.lookup(w, r, u, t.path)
	if src == nil {
		return
	}
	overwrite := !strings.EqualFold(r.Header.Get("Overwrite"), "F")
	if r.Method == "COPY" && src.Entry.IsDir && r.Header.Get("Depth") == "0" {
		h.copyFolderOnly(w, r, u, t.path, dst, overwrite)
		return
	}
	op := h.FS.Move
	if r.Method == "COPY" {
		op = h.FS.Copy
	}
	res, created, err := op(r.Context(), u, t.path, dst, overwrite, conditions(r))
	if err != nil {
		fail(w, r, err)
		return
	}
	h.fileHeaders(w, res.Entry)
	if created {
		w.WriteHeader(http.StatusCreated)
	} else {
		w.WriteHeader(http.StatusNoContent)
	}
}

// copyFolderOnly is COPY of a folder with Depth 0: the folder without its members.
// shortcut: a replaced destination goes to the trash before the folder is made, not in one step.
func (h *Handler) copyFolderOnly(w http.ResponseWriter, r *http.Request, u *users.User, src, dst string, overwrite bool) {
	if dst == src || strings.HasPrefix(src, dst+"/") {
		http.Error(w, "source and destination overlap", http.StatusForbidden)
		return
	}
	status := http.StatusCreated
	switch _, err := h.FS.Stat(r.Context(), u, dst); {
	case err == nil:
		if !overwrite {
			http.Error(w, "destination exists", http.StatusPreconditionFailed)
			return
		}
		if err := h.FS.Delete(r.Context(), u, dst, vfs.Conditions{}); err != nil {
			fail(w, r, err)
			return
		}
		status = http.StatusNoContent
	case !errors.Is(err, files.ErrNotExist):
		fail(w, r, err)
		return
	}
	n, err := h.FS.Mkdir(r.Context(), u, dst)
	if err != nil {
		fail(w, r, err)
		return
	}
	h.fileHeaders(w, n.Entry)
	w.WriteHeader(status)
}

// SafeDownload sets download headers so an uploaded .html/.svg can never run script on our origin
// (session cookie + same-origin DAV would let it act as the viewer). Only plain images and PDFs render inline.
func SafeDownload(w http.ResponseWriter, name string) {
	ct := contentType(name)
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	switch ct {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf":
	default:
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
}
