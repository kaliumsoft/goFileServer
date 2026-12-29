package dav

import (
	"encoding/xml"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/users"
)

const versionsPrefix = "/remote.php/dav/versions/"

// versions serves /remote.php/dav/versions/{user}/versions/{fileid}: PROPFIND lists, GET downloads one version,
// MOVE to …/restore/… restores it. Version names are our version ids; the client treats them as opaque.
func (h *Handler) versions(w http.ResponseWriter, r *http.Request, u *users.User) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, versionsPrefix), "/")
	if !strings.EqualFold(name, u.Username) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) < 2 || parts[0] != "versions" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fileID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var versionID int64
	if len(parts) == 3 {
		if versionID, err = strconv.ParseInt(parts[2], 10, 64); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
	}
	root := h.BasePath + public(r.Context(), versionsPrefix+u.Username+"/versions/"+parts[1]+"/")
	switch {
	case r.Method == "PROPFIND" && len(parts) == 2:
		d, ok := depth(w, r)
		if !ok {
			return
		}
		want, err := parsePropfind(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "bad PROPFIND body", http.StatusBadRequest)
			return
		}
		n, vs, err := h.FS.VersionsByID(r.Context(), u, fileID)
		if err != nil {
			failVersion(w, r, err)
			return
		}
		m := newMultistatus(w)
		m.add(root, []prop{{xml.Name{Space: nsDAV, Local: "resourcetype"}, "<d:collection/>"}}, want)
		if d == 1 {
			for _, v := range vs {
				m.add(root+strconv.FormatInt(v.ID, 10), versionProps(v, n.Entry.Name), want)
			}
		}
		m.send()
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && len(parts) == 3:
		n, _, err := h.FS.VersionsByID(r.Context(), u, fileID)
		if err != nil {
			failVersion(w, r, err)
			return
		}
		f, v, err := h.FS.OpenVersion(r.Context(), u, fileID, versionID)
		if err != nil {
			failVersion(w, r, err)
			return
		}
		defer f.Close()
		SafeDownload(w, n.Entry.Name)
		http.ServeContent(w, r, n.Entry.Name, time.Unix(v.MTime, 0), f)
	case r.Method == "MOVE" && len(parts) == 3:
		if !strings.Contains(r.Header.Get("Destination"), "/versions/"+u.Username+"/restore") {
			http.Error(w, "destination must be the restore folder", http.StatusBadRequest)
			return
		}
		n, _, err := h.FS.VersionsByID(r.Context(), u, fileID)
		if err != nil {
			failVersion(w, r, err)
			return
		}
		if !h.writable(w, r, u, n.ViewPath) {
			return
		}
		if err := h.FS.RestoreVersionByID(r.Context(), u, fileID, versionID); err != nil {
			failVersion(w, r, err)
			return
		}
		w.WriteHeader(http.StatusCreated)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// failVersion is fail, except a missing file or version is 404: here the target itself is what is missing.
func failVersion(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, files.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fail(w, r, err)
}

func versionProps(v files.Version, name string) []prop {
	p := func(ns, local, inner string) prop { return prop{xml.Name{Space: ns, Local: local}, inner} }
	return []prop{
		p(nsDAV, "getlastmodified", time.Unix(v.MTime, 0).UTC().Format(http.TimeFormat)),
		p(nsDAV, "getcontentlength", strconv.FormatInt(v.Size, 10)),
		p(nsDAV, "getcontenttype", escape(contentType(name))),
		p(nsDAV, "resourcetype", ""),
	}
}
