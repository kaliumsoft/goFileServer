package dav

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

const (
	defaultLockTimeout = 30 * time.Minute
	maxLockTimeout     = time.Hour
)

var ifTokens = regexp.MustCompile(`((?i:not)\s+)?<([^<>]+)>`)

// heldTokens returns the tokens the If header presents. A token under Not does not count.
func heldTokens(r *http.Request) map[string]bool {
	out := map[string]bool{}
	for _, m := range ifTokens.FindAllStringSubmatch(r.Header.Get("If"), -1) {
		if m[1] == "" {
			out[m[2]] = true
		}
	}
	return out
}

// writable answers 423 Locked when a path the request writes to is locked by someone else's token. The locks
// themselves live in vfs, which checks them on every write, so this only sends the status early.
func (h *Handler) writable(w http.ResponseWriter, r *http.Request, u *users.User, paths ...string) bool {
	err := h.FS.CheckWritable(r.Context(), u, paths...)
	if errors.Is(err, vfs.ErrLocked) {
		http.Error(w, "locked", http.StatusLocked)
		return false
	}
	if err != nil {
		fail(w, r, err)
		return false
	}
	return true
}

type lockInfo struct {
	Shared *struct{} `xml:"lockscope>shared"`
	Owner  struct {
		Inner string `xml:",innerxml"`
	} `xml:"owner"`
}

var tags = regexp.MustCompile(`<[^>]*>`)

func lockTimeout(r *http.Request) time.Duration {
	for _, part := range strings.Split(r.Header.Get("Timeout"), ",") {
		if n, ok := strings.CutPrefix(strings.TrimSpace(part), "Second-"); ok {
			if s, err := strconv.Atoi(n); err == nil && s > 0 {
				return min(time.Duration(s)*time.Second, maxLockTimeout)
			}
		}
	}
	return defaultLockTimeout
}

func (h *Handler) lock(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	if t.path == "" {
		http.Error(w, "cannot lock the root", http.StatusForbidden)
		return
	}
	// A lock stops everyone else's writes, so only a user who may write here can take or refresh one.
	if n, err := h.FS.Stat(r.Context(), u, t.path); err == nil && n.Permissions&(vfs.Update|vfs.Create|vfs.Delete) == 0 {
		http.Error(w, "read-only", http.StatusForbidden)
		return
	}
	timeout := lockTimeout(r)
	// A request without a body that presents one of our tokens refreshes that lock.
	if r.ContentLength == 0 {
		key, err := h.FS.LockKey(r.Context(), u, t.path)
		if err != nil {
			fail(w, r, err)
			return
		}
		l, err := h.FS.DAVLocks.Refresh(key, heldTokens(r), time.Now().Add(timeout))
		if err != nil {
			fail(w, r, err)
			return
		}
		if key != "" && l != nil {
			h.lockReply(w, r, t, l, http.StatusOK)
			return
		}
		http.Error(w, "no such lock to refresh", http.StatusPreconditionFailed)
		return
	}
	var info lockInfo
	if err := xml.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&info); err != nil {
		http.Error(w, "bad LOCK body", http.StatusBadRequest)
		return
	}
	if info.Shared != nil {
		http.Error(w, "only exclusive locks are supported", http.StatusForbidden)
		return
	}
	if !h.writable(w, r, u, t.path) {
		return // someone else holds it, and a second exclusive lock is not allowed
	}
	if h.FS.DAVLocks.Count(u.Username) >= vfs.MaxLocksPerUser {
		http.Error(w, "too many locks", http.StatusForbidden)
		return
	}
	status := http.StatusOK
	if _, err := h.FS.Stat(r.Context(), u, t.path); errors.Is(err, files.ErrNotExist) {
		// Office and Explorer lock a name before saving it: create the empty file, as Nextcloud does.
		if _, _, err := h.FS.Put(r.Context(), u, t.path, strings.NewReader(""), 0, 0, "", conditionsNone); err != nil {
			fail(w, r, err)
			return
		}
		status = http.StatusCreated
	} else if err != nil {
		fail(w, r, err)
		return
	}
	key, err := h.FS.LockKey(r.Context(), u, t.path)
	if err != nil || key == "" {
		http.Error(w, "parent folder missing", http.StatusConflict)
		return
	}
	b := make([]byte, 16)
	rand.Read(b)
	l := &vfs.Lock{
		Token:    "opaquelocktoken:" + hex.EncodeToString(b),
		Key:      key,
		User:     u.Username,
		Owner:    strings.TrimSpace(html.UnescapeString(tags.ReplaceAllString(info.Owner.Inner, " "))),
		Infinity: !strings.EqualFold(strings.TrimSpace(r.Header.Get("Depth")), "0"),
		Expires:  time.Now().Add(timeout),
	}
	switch err := h.FS.DAVLocks.Add(l, heldTokens(r)); {
	case errors.Is(err, vfs.ErrLocked):
		http.Error(w, "locked", http.StatusLocked) // another LOCK won while this one was saving the file
		return
	case errors.Is(err, vfs.ErrTooManyLocks):
		http.Error(w, "too many locks", http.StatusForbidden)
		return
	case err != nil:
		fail(w, r, err)
		return
	}
	h.lockReply(w, r, t, l, status)
}

func (h *Handler) lockReply(w http.ResponseWriter, r *http.Request, t target, l *vfs.Lock, status int) {
	depth := "0"
	if l.Infinity {
		depth = "infinity"
	}
	w.Header().Set("Lock-Token", "<"+l.Token+">")
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(status)
	io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock>`+
		`<D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>`+depth+`</D:depth>`+
		`<D:owner>`+escape(l.Owner)+`</D:owner><D:timeout>Second-`+strconv.Itoa(int(time.Until(l.Expires).Seconds()))+`</D:timeout>`+
		`<D:locktoken><D:href>`+l.Token+`</D:href></D:locktoken><D:lockroot><D:href>`+escape(h.href(t.prefix, t.path, false))+`</D:href></D:lockroot>`+
		`</D:activelock></D:lockdiscovery></D:prop>`)
}

func (h *Handler) unlock(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	tok := strings.Trim(strings.TrimSpace(r.Header.Get("Lock-Token")), "<>")
	key, err := h.FS.LockKey(r.Context(), u, t.path)
	if err == nil && key != "" {
		removed, err := h.FS.DAVLocks.Remove(key, tok)
		if err != nil {
			fail(w, r, err)
			return
		}
		if removed {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	http.Error(w, "no such lock", http.StatusConflict)
}
