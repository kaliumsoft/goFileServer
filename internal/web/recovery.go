package web

import (
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/slm"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

type recoveryTab struct {
	Name, URL string
	Current   bool
}

type recoveryRow struct {
	ID                            int64
	Name, Space, Path, Size, When string
	Versions                      int
	IsDir                         bool
}

// recoveryData is the "Recovery & cleanup" admin tab.
type recoveryData struct {
	View, Done, Summary, MatchSize string
	Tabs                           []recoveryTab
	Spaces                         []vfs.Space
	Space, Before                  int64
	IDs                            []int64
	Preview                        bool
	MatchCount                     int
	Rows                           []recoveryRow
	Pager                          map[string]any
}

func recoveryView(r *http.Request) string {
	if r.Method == http.MethodPost {
		if strings.Contains(r.URL.Path, "/versions/") {
			return "versions"
		}
		return "trash"
	}
	q := r.URL.Query()
	if q.Get("tab") == "quarantine" {
		return "quarantine"
	}
	switch v := q.Get("view"); v {
	case "versions", "quarantine", "mirror":
		return v
	}
	return "trash"
}

func formIDs(values []string) ([]int64, error) {
	var ids []int64
	for _, v := range values {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			return nil, errBadForm
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// purgeSelection reads the confirm form. A bad "before" must never fall back to another selection.
func purgeSelection(r *http.Request) (sel vfs.Selection, err error) {
	if err := r.ParseForm(); err != nil {
		return sel, errBadForm
	}
	if sel.Space, err = strconv.ParseInt(r.PostFormValue("space"), 10, 64); err != nil {
		return sel, errBadForm
	}
	if sel.Before, err = strconv.ParseInt(r.PostFormValue("before"), 10, 64); err != nil || sel.Before < 0 {
		return sel, errBadForm
	}
	sel.IDs, err = formIDs(r.PostForm["id"])
	return sel, err
}

func (h *Handler) recoveryRestore(r *http.Request) (int, error) {
	id, err := pathID(r)
	if err != nil {
		return -1, err
	}
	admin := h.session(r).User
	sid, view, err := h.FS.AdminRestoreTrash(r.Context(), admin, id)
	if err != nil {
		return -1, fmt.Errorf("could not restore: %s", reason(err))
	}
	spaces, err := h.FS.Spaces(r.Context(), admin)
	if err != nil {
		slog.WarnContext(r.Context(), "restored item's space not named", "err", err)
	}
	for _, s := range spaces {
		if s.ID == sid {
			view = s.Name + ", " + view
		}
	}
	if err := r.ParseForm(); err != nil {
		return -1, errBadForm
	}
	r.Form.Set("landed", view) // adminDoN carries it to the page
	return -1, nil
}

func (h *Handler) recoveryPurgeTrash(r *http.Request) (int, error) {
	sel, err := purgeSelection(r)
	if err != nil {
		return -1, err
	}
	n, err := h.FS.AdminPurgeTrash(r.Context(), h.session(r).User, sel)
	if err != nil {
		return n, fmt.Errorf("%d item(s) purged, then: %w", n, err)
	}
	return n, nil
}

func (h *Handler) recoveryPurgeVersions(r *http.Request) (int, error) {
	sel, err := purgeSelection(r)
	if err != nil {
		return -1, err
	}
	n, err := h.FS.AdminPurgeVersions(r.Context(), h.session(r).User, sel)
	if err != nil {
		return n, fmt.Errorf("%d version(s) purged, then: %w", n, err)
	}
	return n, nil
}

func (h *Handler) recoveryPage(r *http.Request, admin *users.User) (*recoveryData, error) {
	ctx := r.Context()
	d := &recoveryData{View: recoveryView(r), Pager: map[string]any{}}
	base := h.basePath() + "/admin?tab=recovery&view="
	for _, t := range [][2]string{{"trash", "Trash"}, {"versions", "Versions"}, {"quarantine", "Quarantine"}, {"mirror", "Mirror trash"}} {
		d.Tabs = append(d.Tabs, recoveryTab{t[1], base + t[0], t[0] == d.View})
	}
	if d.View == "quarantine" {
		return d, nil // renderAdmin fills it
	}
	d.Space, _ = strconv.ParseInt(r.FormValue("space"), 10, 64)
	if r.Method == http.MethodGet {
		if n, err := strconv.Atoi(r.URL.Query().Get("purged")); err == nil {
			d.Done = strconv.Itoa(n) + " purged."
		}
		if at := r.URL.Query().Get("landed"); at != "" {
			d.Done = "Restored to " + at
		}
	}
	var err error
	if d.Spaces, err = h.FS.Spaces(ctx, admin); err != nil {
		return nil, err
	}
	names := map[int64]string{}
	for _, s := range d.Spaces {
		names[s.ID] = s.Name
	}
	spaceName := func(id int64) string {
		if n := names[id]; n != "" {
			return n
		}
		return "Storage #" + strconv.FormatInt(id, 10)
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	// load reads page n; a page past the end (after a purge) gives the last one.
	load := func(n int) (total int, err error) {
		offset := (n - 1) * pageSize
		d.Rows = nil
		switch d.View {
		case "trash":
			items, total, size, err := h.FS.AdminTrash(ctx, admin, d.Space, pageSize, offset)
			for _, t := range items {
				d.Rows = append(d.Rows, recoveryRow{ID: t.ID, Name: path.Base(t.OriginalPath), Space: spaceName(t.StorageID), Path: t.OriginalPath, Size: sizeText(t.Size), When: when(t.DeletedAt), IsDir: t.IsDir})
			}
			d.Summary = fmt.Sprintf("%d item(s), %s", total, sizeText(size))
			return total, err
		case "versions":
			items, total, err := h.FS.AdminVersions(ctx, admin, d.Space, pageSize, offset)
			for _, v := range items {
				// The list has no path column, so the name is the path.
				d.Rows = append(d.Rows, recoveryRow{ID: v.FileID, Name: v.Path, Space: spaceName(v.StorageID), Path: v.Path, Size: sizeText(v.Size), Versions: v.Versions})
			}
			d.Summary = fmt.Sprintf("%d file(s) with older versions", total)
			return total, err
		default:
			items, total, size, err := slm.ListDeleted(ctx, h.Files.DB, pageSize, offset)
			for _, c := range items {
				d.Rows = append(d.Rows, recoveryRow{Name: "storage " + strconv.FormatInt(c.StorageID, 10) + ": " + c.ObjectKey, Space: spaceName(c.SourceSID), Path: c.SourcePath, Size: sizeText(c.Size), When: when(c.DeletedAt)})
			}
			d.Summary = fmt.Sprintf("%d copies, %s", total, sizeText(size))
			return total, err
		}
	}
	total, err := load(page)
	if err != nil {
		return nil, err
	}
	pages := max(1, (total+pageSize-1)/pageSize)
	if page > pages {
		page = pages
		if _, err := load(page); err != nil {
			return nil, err
		}
	}
	d.Pager["Total"] = total
	addPager(d.Pager, page, pages, func(n int) string {
		return base + d.View + "&space=" + strconv.FormatInt(d.Space, 10) + "&page=" + strconv.Itoa(n)
	})

	if d.View == "mirror" || r.Method != http.MethodGet || r.URL.Query().Get("preview") == "" {
		return d, nil
	}
	d.Preview = true
	sel := vfs.Selection{Space: d.Space}
	if v := r.URL.Query().Get("older"); v != "" {
		days, err := strconv.ParseInt(v, 10, 32)
		if err != nil || days < 1 || d.Space <= 0 {
			return d, nil
		}
		// The confirm form carries this time, so the purge removes what was counted here.
		sel.Before = max(1, time.Now().Unix()-days*24*60*60)
	} else if sel.IDs, err = formIDs(r.URL.Query()["id"]); err != nil {
		return d, nil
	}
	var size int64
	if d.View == "trash" {
		d.MatchCount, size, err = h.FS.AdminTrashMatch(ctx, admin, sel)
	} else {
		d.MatchCount, size, err = h.FS.AdminVersionsMatch(ctx, admin, sel)
	}
	d.Before, d.IDs, d.MatchSize = sel.Before, sel.IDs, sizeText(size)
	return d, err
}
