package ocs

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/dav"
)

// DirectTTL is how long a direct link works, as in Nextcloud.
const DirectTTL = 8 * time.Hour

// DirectPath prefixes direct links. Whoever has one can read its file, so logs must hide what follows.
const DirectPath = "/remote.php/direct/"

func directKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "direct:" + hex.EncodeToString(sum[:])
}

// direct makes a link to one file for a player that cannot sign in, as the Nextcloud apps do to stream a video.
func (h *Handler) direct(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		reply(w, r, http.StatusMethodNotAllowed, nil)
		return
	}
	u := auth.From(r.Context()).User
	id, err := strconv.ParseInt(r.FormValue("fileId"), 10, 64)
	if err != nil {
		reply(w, r, http.StatusNotFound, nil)
		return
	}
	n, err := h.FS.StatByID(r.Context(), u, id)
	if err != nil || n.Entry.IsDir {
		reply(w, r, http.StatusNotFound, nil)
		return
	}
	b := make([]byte, 32)
	rand.Read(b) // never fails
	token := hex.EncodeToString(b)
	if err := h.Auth.KV.Set(r.Context(), directKey(token), strconv.FormatInt(u.ID, 10)+":"+strconv.FormatInt(id, 10), DirectTTL); err != nil {
		reply(w, r, http.StatusServiceUnavailable, nil)
		return
	}
	reply(w, r, 200, map[string]any{"url": h.BaseURL + DirectPath + token})
}

// ServeDirect sends the file of a direct link, if its maker can still read it.
func (h *Handler) ServeDirect(w http.ResponseWriter, r *http.Request) {
	v, err := h.Auth.KV.Get(r.Context(), directKey(r.PathValue("token")))
	uid, fid, ok := strings.Cut(v, ":")
	if err != nil || !ok {
		http.NotFound(w, r)
		return
	}
	userID, _ := strconv.ParseInt(uid, 10, 64)
	fileID, _ := strconv.ParseInt(fid, 10, 64)
	u, err := h.Auth.Users.ByID(r.Context(), userID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	n, err := h.FS.StatByID(r.Context(), u, fileID) // refuses disabled users and lost access
	if err != nil || n.Entry.IsDir {
		http.NotFound(w, r)
		return
	}
	f, err := h.Files.Open(r.Context(), n.Entry.StorageID, n.Entry.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	dav.SafeDownload(w, path.Base(n.Entry.Path))
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, path.Base(n.Entry.Path), time.Unix(n.Entry.MTime, 0), f)
}
