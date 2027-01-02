package web

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"kaliumstorage/internal/files"
	"kaliumstorage/internal/storage"
	"kaliumstorage/internal/vfs"
)

// itemInfo answers the file list's Info dialog with label and value pairs. Server paths and link tokens are left out.
func (h *Handler) itemInfo(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	p := r.URL.Query().Get("path")
	n, err := h.FS.Stat(r.Context(), id.User, p)
	if errors.Is(err, files.ErrNotExist) || errors.Is(err, files.ErrNotDir) || errors.Is(err, files.ErrInvalid) || errors.Is(err, vfs.ErrForbidden) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fail := func(err error) {
		slog.Warn("item info", "err", err)
		http.Error(w, "could not read the item", http.StatusInternalServerError)
	}
	if err != nil {
		fail(err)
		return
	}
	ctx, e, db := r.Context(), n.Entry, h.FS.Files.DB
	var rows [][2]string
	add := func(label, value string) {
		if value != "" {
			rows = append(rows, [2]string{label, value})
		}
	}
	stamp := func(t int64) string { return time.Unix(t, 0).UTC().Format("02 Jan 2006, 15:04:05 UTC") }
	kind := "File"
	if e.IsDir {
		kind = "Folder"
	}
	add("Name", e.Name)
	add("Location", "/"+strings.Trim(p, "/"))
	add("Type", kind)
	add("Size", fmt.Sprintf("%s (%d bytes)", sizeText(e.Size), e.Size))
	add("Modified", stamp(e.MTime))
	if e.IsDir {
		var count int
		if err := db.QueryRow(ctx, `SELECT COUNT(*) FROM filecache WHERE parent_id = ? AND name <> ?`, e.ID, storage.Internal).Scan(&count); err != nil {
			fail(err)
			return
		}
		add("Items", fmt.Sprintf("%d indexed", count))
	} else {
		var day sql.NullString
		var reads sql.NullInt64
		if err := db.QueryRow(ctx, `SELECT MAX(day), SUM(reads) FROM slm_access_buckets WHERE file_id = ?`, e.ID).Scan(&day, &reads); err != nil {
			fail(err)
			return
		}
		if day.Valid {
			add("Last read", fmt.Sprintf("%s (%d reads recorded)", day.String, reads.Int64))
		} else {
			add("Last read", "none recorded")
		}
		var digest string
		if err := db.QueryRow(ctx, `SELECT sha256 FROM filecache WHERE id = ?`, e.ID).Scan(&digest); err != nil {
			fail(err)
			return
		}
		add("SHA-256", digest)
		add("Checksum", e.Checksum)
		if _, versions, err := h.FS.Versions(ctx, id.User, p); err == nil {
			add("Old versions", fmt.Sprint(len(versions)))
		}
	}
	add("ETag", e.ETag)
	add("File ID", fmt.Sprint(e.ID))
	var allowed []string
	for _, perm := range []struct {
		bit  int
		name string
	}{{vfs.Read, "read"}, {vfs.Update, "edit"}, {vfs.Create, "create"}, {vfs.Delete, "delete"}, {vfs.SharePermission, "share"}} {
		if n.Permissions&perm.bit != 0 {
			allowed = append(allowed, perm.name)
		}
	}
	add("You can", strings.Join(allowed, ", "))
	if n.ShareID != 0 {
		if owner, err := h.Auth.Users.ByID(ctx, n.OwnerID); err == nil {
			add("Shared with you by", owner.Username)
		}
	}
	shares, err := h.FS.MyShares(ctx, id.User)
	if err != nil {
		fail(err)
		return
	}
	found := 0
	for _, sh := range shares {
		if sh.FileID != e.ID {
			continue
		}
		who := "public link"
		if sh.Type != "link" {
			who = sh.Type + " " + sh.Recipient
		}
		if sh.HasPassword {
			who += ", password"
		}
		if sh.ExpiresAt != 0 {
			who += ", expires " + time.Unix(sh.ExpiresAt, 0).UTC().Format("02 Jan 2006")
		}
		add("Shared by you", who)
		found++
	}
	if found == 0 {
		add("Shared by you", "not shared")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(rows)
}
