package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/slm"
	"ncclone/internal/storage"
	"ncclone/internal/vfs"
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
		slog.WarnContext(r.Context(), "item info", "err", err)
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
		placement, err := slm.FilePlacement(ctx, db, e)
		if err != nil {
			fail(err)
			return
		}
		var names map[int64]string
		if id.User.IsAdmin {
			names, err = placementNames(ctx, db, placement)
			if err != nil {
				fail(err)
				return
			}
		}
		addPlacement(placement, names, add)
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

func placementNames(ctx context.Context, d *db.DB, p slm.Placement) (map[int64]string, error) {
	args := []any{p.Current, p.Next}
	for _, id := range p.Mirrors {
		args = append(args, id)
	}
	rows, err := d.Query(ctx, `SELECT s.id, COALESCE((SELECT MIN(m.mount_point) FROM mounts m WHERE m.storage_id=s.id),
		(SELECT MIN('Home of ' || username) FROM users WHERE home_storage_id=s.id), ''), s.config
		FROM storages s WHERE s.id IN (?`+strings.Repeat(",?", len(args)-1)+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[int64]string)
	for rows.Next() {
		var id int64
		var name, raw string
		if err := rows.Scan(&id, &name, &raw); err != nil {
			return nil, err
		}
		if name == "" {
			var c struct{ Root, Bucket string }
			if json.Unmarshal([]byte(raw), &c) == nil {
				name = c.Bucket
				if c.Root != "" {
					name = filepath.Base(c.Root)
				}
			}
		}
		names[id] = name
	}
	return names, rows.Err()
}

func addPlacement(p slm.Placement, names map[int64]string, add func(string, string)) {
	named := func(label string, id int64) string {
		if names[id] != "" {
			return label + " · " + names[id]
		}
		return label
	}
	mirrors := "No verified copies"
	if len(p.Mirrors) == 1 {
		mirrors = "1 verified copy"
	} else if len(p.Mirrors) > 1 {
		mirrors = fmt.Sprintf("%d verified copies", len(p.Mirrors))
	}
	for _, id := range p.Mirrors {
		mirrors = named(mirrors, id)
	}
	add("Mirrors", mirrors)
	current := "Source"
	if p.Current == 0 {
		current = "In transition"
	} else if p.Tier < 0 {
		current = "Tiered"
	} else if p.Tier > 0 {
		current = fmt.Sprintf("Tier %d", p.Tier)
	}
	add("Current tier", named(current, p.Current))
	if p.Next == 0 {
		add("Next move", p.Status)
		return
	}
	target := named(fmt.Sprintf("tier %d", p.Tier+1), p.Next)
	left := p.EligibleAt - time.Now().Unix()
	if left <= 0 {
		add("Next move", "Eligible now for "+target)
		return
	}
	wait := fmt.Sprintf("%ds", left)
	if left >= 60 {
		minutes := (left + 59) / 60
		wait = fmt.Sprintf("%dm", minutes)
		if minutes >= 60 {
			wait = fmt.Sprintf("%dh %dm", minutes/60, minutes%60)
		}
	}
	add("Next move", fmt.Sprintf("Eligible for %s in %s if unread (%s UTC)", target, wait, when(p.EligibleAt)))
}
