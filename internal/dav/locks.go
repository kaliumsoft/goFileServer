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
	"sync"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/users"
)

// shortcut: locks live in memory (exclusive write locks only), so a restart drops them and they are not shared between
// processes; fine for the single-node design, move to a DB table if that ever changes.
type lock struct {
	token, key, owner string // key is "user/path"
	infinity          bool
	expires           time.Time
}

type lockTable struct {
	mu sync.Mutex
	m  map[string]*lock // by token
}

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

func lockKey(u *users.User, p string) string { return u.Username + "/" + p }

// blocked reports whether a lock on key (or above it with depth infinity, or below it) is not covered by the request's tokens.
func (t *lockTable) blocked(key string, held map[string]bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.blockedLocked(key, held)
}

// add inserts l unless a lock blocks it. Check and insert are one step, so two LOCKs cannot both win.
func (t *lockTable) add(l *lock, held map[string]bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.blockedLocked(l.key, held) {
		return false
	}
	t.m[l.token] = l
	return true
}

// drop removes the locks at key and below it (the file was deleted or overwritten).
func (t *lockTable) drop(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for tok, l := range t.m {
		if l.key == key || strings.HasPrefix(l.key, key+"/") {
			delete(t.m, tok)
		}
	}
}

// move re-keys the locks at oldKey and below it to newKey, so their tokens keep working at the new name.
func (t *lockTable) move(oldKey, newKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.m {
		if l.key == oldKey || strings.HasPrefix(l.key, oldKey+"/") {
			l.key = newKey + l.key[len(oldKey):]
		}
	}
}

func (t *lockTable) blockedLocked(key string, held map[string]bool) bool {
	now := time.Now()
	for tok, l := range t.m {
		if now.After(l.expires) {
			delete(t.m, tok)
			continue
		}
		hit := l.key == key || strings.HasPrefix(l.key, key+"/") || (l.infinity && strings.HasPrefix(key, l.key+"/"))
		if hit && !held[tok] {
			return true
		}
	}
	return false
}

// writable answers 423 Locked when a path the request writes to is locked by someone else's token.
func (h *Handler) writable(w http.ResponseWriter, r *http.Request, u *users.User, paths ...string) bool {
	held := heldTokens(r)
	for _, p := range paths {
		if p != "" && h.locks.blocked(lockKey(u, p), held) {
			http.Error(w, "locked", http.StatusLocked)
			return false
		}
	}
	return true
}

type lockInfo struct {
	Owner struct {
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
	timeout := lockTimeout(r)
	key := lockKey(u, t.path)
	h.locks.mu.Lock()
	if h.locks.m == nil {
		h.locks.m = map[string]*lock{}
	}
	h.locks.mu.Unlock()

	// A request without a body that presents one of our tokens refreshes that lock.
	if r.ContentLength == 0 {
		held := heldTokens(r)
		h.locks.mu.Lock()
		for tok, l := range h.locks.m {
			if held[tok] && l.key == key && time.Now().Before(l.expires) {
				l.expires = time.Now().Add(timeout)
				h.locks.mu.Unlock()
				h.lockReply(w, r, t, l, http.StatusOK)
				return
			}
		}
		h.locks.mu.Unlock()
		http.Error(w, "no such lock to refresh", http.StatusPreconditionFailed)
		return
	}
	var info lockInfo
	if err := xml.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&info); err != nil {
		http.Error(w, "bad LOCK body", http.StatusBadRequest)
		return
	}
	if !h.writable(w, r, u, t.path) {
		return // someone else holds it, and a second exclusive lock is not allowed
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
	b := make([]byte, 16)
	rand.Read(b)
	l := &lock{
		token:    "opaquelocktoken:" + hex.EncodeToString(b),
		key:      key,
		owner:    strings.TrimSpace(html.UnescapeString(tags.ReplaceAllString(info.Owner.Inner, " "))),
		infinity: !strings.EqualFold(strings.TrimSpace(r.Header.Get("Depth")), "0"),
		expires:  time.Now().Add(timeout),
	}
	if !h.locks.add(l, heldTokens(r)) {
		http.Error(w, "locked", http.StatusLocked) // another LOCK won while this one was saving the file
		return
	}
	h.lockReply(w, r, t, l, status)
}

func (h *Handler) lockReply(w http.ResponseWriter, r *http.Request, t target, l *lock, status int) {
	depth := "0"
	if l.infinity {
		depth = "infinity"
	}
	w.Header().Set("Lock-Token", "<"+l.token+">")
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(status)
	io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock>`+
		`<D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>`+depth+`</D:depth>`+
		`<D:owner>`+escape(l.owner)+`</D:owner><D:timeout>Second-`+strconv.Itoa(int(time.Until(l.expires).Seconds()))+`</D:timeout>`+
		`<D:locktoken><D:href>`+l.token+`</D:href></D:locktoken><D:lockroot><D:href>`+escape(h.href(t.prefix, t.path, false))+`</D:href></D:lockroot>`+
		`</D:activelock></D:lockdiscovery></D:prop>`)
}

func (h *Handler) unlock(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	tok := strings.Trim(strings.TrimSpace(r.Header.Get("Lock-Token")), "<>")
	h.locks.mu.Lock()
	defer h.locks.mu.Unlock()
	if l, ok := h.locks.m[tok]; ok && l.key == lockKey(u, t.path) {
		delete(h.locks.m, tok)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Error(w, "no such lock", http.StatusConflict)
}
