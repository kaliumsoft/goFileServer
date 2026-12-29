package dav

import (
	"encoding/xml"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/users"
)

const trashbinPrefix = "/remote.php/dav/trashbin/"

// trashbin serves /remote.php/dav/trashbin/{user}/trash: PROPFIND lists, MOVE to …/restore/… restores,
// DELETE of an item purges it and DELETE of the trash itself empties it.
func (h *Handler) trashbin(w http.ResponseWriter, r *http.Request, u *users.User) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, trashbinPrefix), "/")
	if !strings.EqualFold(name, u.Username) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	root := h.BasePath + public(r.Context(), trashbinPrefix+u.Username+"/trash/")
	rest = strings.Trim(rest, "/")
	items, err := h.FS.TrashItems(r.Context(), u)
	if err != nil {
		fail(w, r, err)
		return
	}
	switch {
	case r.Method == "PROPFIND" && (rest == "trash" || rest == ""):
		d, ok := depth(w, r)
		if !ok {
			return
		}
		want, err := parsePropfind(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "bad PROPFIND body", http.StatusBadRequest)
			return
		}
		m := newMultistatus(w)
		m.add(root, []prop{{xml.Name{Space: nsDAV, Local: "resourcetype"}, "<d:collection/>"}}, want)
		if d == 1 {
			for _, t := range items {
				m.add(root+url.PathEscape(trashSegment(t)), trashProps(t), want)
			}
		}
		m.send()
	case r.Method == "MOVE" && strings.HasPrefix(rest, "trash/"):
		if !strings.Contains(r.Header.Get("Destination"), "/trashbin/"+u.Username+"/restore") {
			http.Error(w, "destination must be the restore folder", http.StatusBadRequest)
			return
		}
		seg := strings.TrimPrefix(rest, "trash/")
		for _, t := range items {
			if trashSegment(t) == seg {
				if !h.writable(w, r, u, t.ViewPath) {
					return
				}
				if _, err := h.FS.RestoreTrash(r.Context(), u, t.ID); err != nil {
					fail(w, r, err)
					return
				}
				w.WriteHeader(http.StatusCreated)
				return
			}
		}
		http.Error(w, "not found", http.StatusNotFound)
	case r.Method == http.MethodDelete && rest == "trash":
		if err := h.FS.EmptyTrash(r.Context(), u); err != nil {
			fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasPrefix(rest, "trash/"):
		seg := strings.TrimPrefix(rest, "trash/")
		for _, t := range items {
			if trashSegment(t) == seg {
				if err := h.FS.PurgeTrash(r.Context(), u, t.ID); err != nil {
					fail(w, r, err)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		http.Error(w, "not found", http.StatusNotFound)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// trashSegment is the item's URL name: original name plus the trash id, which keeps same-named deletions apart.
func trashSegment(t files.TrashEntry) string {
	return path.Base(t.ViewPath) + ".d" + strconv.FormatInt(t.ID, 10)
}

func trashProps(t files.TrashEntry) []prop {
	p := func(ns, local, inner string) prop { return prop{xml.Name{Space: ns, Local: local}, inner} }
	out := []prop{
		p(nsDAV, "getlastmodified", time.Unix(t.DeletedAt, 0).UTC().Format(http.TimeFormat)),
		p(nsNC, "trashbin-filename", escape(path.Base(t.ViewPath))),
		p(nsNC, "trashbin-original-location", escape(strings.TrimPrefix(t.ViewPath, "/"))),
		p(nsNC, "trashbin-deletion-time", strconv.FormatInt(t.DeletedAt, 10)),
		p(nsOC, "size", strconv.FormatInt(t.Size, 10)),
	}
	if t.IsDir {
		return append(out, p(nsDAV, "resourcetype", "<d:collection/>"))
	}
	return append(out, p(nsDAV, "resourcetype", ""), p(nsDAV, "getcontentlength", strconv.FormatInt(t.Size, 10)))
}
