package web

import (
	"encoding/json"
	"errors"
	"log/slog"
	"ncclone/internal/config"
	"ncclone/internal/files"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"ncclone/internal/auth"
	"ncclone/internal/slm"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

func (h *Handler) registerAdmin(mux *http.ServeMux) {
	startPerfSampler()
	mux.HandleFunc("GET /admin/perf", h.perfFragment)
	mux.HandleFunc("POST /admin/perf/jobs/{id}/ack", h.ackJobErrorHandler)
	mux.HandleFunc("POST /admin/perf/ack-all", h.ackAllJobErrorsHandler)
	mux.HandleFunc("POST /admin/storages/{id}/accept-empty", h.adminDo(h.storageAcceptEmpty))
	mux.HandleFunc("POST /admin/pending/homes/{id}/delete", h.adminDo(h.leftoverDelete))
	mux.HandleFunc("GET /admin", h.adminPage)
	mux.HandleFunc("POST /admin/users", h.adminDo(h.userCreate))
	mux.HandleFunc("POST /admin/users/{id}", h.adminDo(h.userUpdate))
	mux.HandleFunc("POST /admin/users/{id}/delete", h.adminDo(h.userDelete))
	mux.HandleFunc("POST /admin/apppasswords/{id}/revoke", h.adminDo(h.appPasswordRevoke))
	mux.HandleFunc("POST /admin/groups", h.adminDo(h.groupCreate))
	mux.HandleFunc("POST /admin/groups/{id}", h.adminDo(h.groupRename))
	mux.HandleFunc("POST /admin/groups/{id}/delete", h.adminDo(h.groupDelete))
	mux.HandleFunc("GET /admin/browse", h.adminBrowse)
	mux.HandleFunc("POST /admin/folders", h.adminDo(h.folderCreate))
	mux.HandleFunc("POST /admin/folders/{id}", h.adminDo(h.folderUpdate))
	mux.HandleFunc("POST /admin/folders/{id}/delete", h.adminDo(h.folderDelete))
	mux.HandleFunc("POST /admin/mounts", h.adminDoN(h.mountCreate))
	mux.HandleFunc("POST /admin/mounts/{id}/rescan", h.adminDoN(h.mountRescan))
	mux.HandleFunc("POST /admin/mounts/rescan", h.adminDo(h.mountRescanAll))
	mux.HandleFunc("POST /admin/mounts/{id}", h.adminDo(h.mountUpdate))
	mux.HandleFunc("POST /admin/mounts/{id}/keys", h.adminDo(h.mountKeys))
	mux.HandleFunc("POST /admin/oidc", h.adminDo(h.oidcSave))
	mux.HandleFunc("POST /admin/oidc/{id}/delete", h.adminDo(h.oidcDelete))
	mux.HandleFunc("POST /admin/mounts/{id}/delete", h.adminDo(h.mountDelete))
	mux.HandleFunc("POST /admin/recovery/trash/{id}/restore", h.adminDoN(h.recoveryRestore))
	mux.HandleFunc("POST /admin/recovery/trash/purge", h.adminDoN(h.recoveryPurgeTrash))
	mux.HandleFunc("POST /admin/recovery/versions/purge", h.adminDoN(h.recoveryPurgeVersions))
}

func (h *Handler) storageAcceptEmpty(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	marker, err := h.FS.Files.AcceptEmpty(r.Context(), id)
	if err != nil {
		return err
	}
	slog.WarnContext(r.Context(), "admin accepted empty storage", "storage", id, "marker", marker, "user", h.session(r).User.Username)
	return nil
}

// leftoverDelete permanently removes the home folder of a deleted account.
func (h *Handler) leftoverDelete(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := h.FS.Files.RemoveLeftoverHome(r.Context(), id); err != nil {
		return err
	}
	slog.WarnContext(r.Context(), "admin removed the home of a deleted account", "storage", id, "user", h.session(r).User.Username)
	return nil
}

type pendingHome struct {
	files.LeftoverHome
	SizeText string
}

// oidcRow carries BasePath into the shared provider form.
type oidcRow struct {
	config.OIDCProvider
	BasePath string
}

type userRow struct {
	*users.User
	AppPasswords []users.AppPassword
	QuotaGB      string
	Groups       map[int64]bool // all memberships, for the badges
	LocalGroups  map[int64]bool // those the form saves
}

type slmStorageRow struct {
	ID    int64
	Label string
}

// adminDo guards a POST action: admin session + same origin; err becomes a message on the admin page.
func (h *Handler) adminDo(act func(r *http.Request) error) http.HandlerFunc {
	return h.adminDoN(func(r *http.Request) (int, error) { return -1, act(r) })
}

// adminDoN is adminDo for actions that report a count (folders rescanned); a count >= 0 is shown after the redirect.
func (h *Handler) adminDoN(act func(r *http.Request) (int, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := h.session(r)
		if id == nil || !id.User.IsAdmin || !h.Auth.SameOrigin(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		n, err := act(r)
		if err != nil {
			h.renderAdmin(w, r, id, err.Error(), http.StatusBadRequest) // admin-only page: show the reason
			return
		}
		to := h.basePath() + "/admin?tab=" + adminTab(r)
		if adminTab(r) == "recovery" {
			space, _ := strconv.ParseInt(r.FormValue("space"), 10, 64)
			to += "&view=" + recoveryView(r) + "&space=" + strconv.FormatInt(space, 10)
			if at := r.Form.Get("landed"); at != "" {
				to += "&landed=" + url.QueryEscape(at)
			}
			if n >= 0 {
				to += "&purged=" + strconv.Itoa(n)
			}
		} else if n >= 0 {
			to += "&scanned=" + strconv.Itoa(n)
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
}

// adminTab is the section to show: a POST stays on the section it changed, a GET reads ?tab=.
func adminTab(r *http.Request) string {
	if r.Method == http.MethodPost {
		p := r.URL.Path
		switch {
		case strings.Contains(p, "/admin/recovery"):
			return "recovery"
		case strings.Contains(p, "/admin/mounts"):
			return "mounts"
		case strings.Contains(p, "/admin/groups"):
			return "groups"
		case strings.Contains(p, "/admin/folders"):
			return "folders"
		case strings.Contains(p, "/admin/oidc"):
			return "sso"
		case strings.Contains(p, "/admin/perf/"):
			return "perf"
		case strings.Contains(p, "/admin/pending"):
			return "pending"
		case strings.Contains(p, "/admin/slm"), strings.Contains(p, "/api/admin/slm"):
			return "slm"
		}
		return "users"
	}
	if t := r.URL.Query().Get("tab"); t == "groups" || t == "folders" || t == "mounts" || t == "sso" || t == "slm" || t == "recovery" || t == "pending" || t == "perf" {
		return t
	} else if t == "quarantine" { // the old tab, now a view of recovery
		return "recovery"
	}
	return "users"
}

var errBadForm = errors.New("invalid form value")

func (h *Handler) adminPage(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Redirect(w, r, h.basePath()+"/login", http.StatusSeeOther)
		return
	}
	if !id.User.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	h.renderAdmin(w, r, id, "", http.StatusOK)
}

func (h *Handler) renderAdmin(w http.ResponseWriter, r *http.Request, id *auth.Identity, msg string, code int) {
	ctx := r.Context()
	us, err := h.Auth.Users.List(ctx)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	groups, _ := h.Auth.Users.Groups(ctx)
	mounts, _ := h.FS.Mounts(ctx)
	folders, _ := h.FS.GroupFolders(ctx)
	saved, _ := h.Auth.Users.OIDCProviders(ctx)
	var slmPolicies []slm.Policy
	var slmPlans []slm.StoredPlan
	var slmStatus map[int64]slm.Status
	var slmStorages []slmStorageRow
	var slmSourceStorages []slmStorageRow
	slmDrains, err := slm.ListTierDrains(ctx, h.Files.DB)
	if err != nil {
		slog.ErrorContext(ctx, "list tier drains", "err", err)
	}
	pendingCount := 0
	for _, drain := range slmDrains {
		if drain.State != "done" {
			pendingCount++
		}
	}
	slmSourceMigrations := map[int64]slm.SourceMigration{}
	slmNames := make(map[int64]string)
	if adminTab(r) == "slm" {
		slmPolicies, _ = slm.ListAllPolicies(ctx, h.Files.DB)
		slmPlans, _ = slm.ListPlans(ctx, h.Files.DB)
		slmSourceMigrations, _ = slm.ListTierSourceMigrations(ctx, h.Files.DB)
		slmStatus, _ = slm.PolicyStatuses(ctx, h.Files.DB, slmPolicies)
		if rows, err := h.Files.DB.Query(ctx, `SELECT s.id, s.kind, s.config, COALESCE((SELECT MIN(m.mount_point) FROM mounts m WHERE m.storage_id=s.id), ''), s.slm_only,
			EXISTS(SELECT 1 FROM mounts WHERE storage_id=s.id) OR EXISTS(SELECT 1 FROM users WHERE home_storage_id=s.id)
			OR EXISTS(SELECT 1 FROM group_folders WHERE storage_id=s.id) OR EXISTS(SELECT 1 FROM slm_policy_destinations WHERE storage_id=s.id)
			OR EXISTS(SELECT 1 FROM slm_policies WHERE storage_id=s.id OR destination_storage_id=s.id)
			OR EXISTS(SELECT 1 FROM slm_tiered WHERE storage_id=s.id)
			OR EXISTS(SELECT 1 FROM slm_tier_drains WHERE state<>'done' AND (source_storage_id=s.id OR target_storage_id=s.id))
			OR EXISTS(SELECT 1 FROM slm_source_migrations WHERE state<>'done' AND (source_storage_id=s.id OR target_storage_id=s.id))
			FROM storages s ORDER BY s.id`); err == nil {
			defer rows.Close()
			for rows.Next() {
				var id int64
				var kind, raw, mount string
				var slmOnly, used bool
				if rows.Scan(&id, &kind, &raw, &mount, &slmOnly, &used) != nil {
					continue
				}
				var c struct{ Root, Bucket, Endpoint string }
				_ = json.Unmarshal([]byte(raw), &c)
				name := c.Root
				if c.Bucket != "" {
					name = c.Bucket
					if c.Endpoint != "" {
						name += " @ " + c.Endpoint
					}
				}
				if mount != "" {
					name = mount
				}
				if name == "" {
					name = "Storage #" + strconv.FormatInt(id, 10)
				}
				label := name + " · " + kind + " · storage #" + strconv.FormatInt(id, 10)
				slmNames[id] = name // also of unused storages: old rows show their names
				if !used {
					continue
				}
				if !slmOnly && kind != "removed" {
					slmSourceStorages = append(slmSourceStorages, slmStorageRow{ID: id, Label: label})
				}
				if slmOnly {
					slmStorages = append(slmStorages, slmStorageRow{ID: id, Label: label})
				}
			}
		}
	}
	var quarantine slm.QuarantinePage
	quarantinePager := map[string]any{}
	var recovery *recoveryData
	if adminTab(r) == "recovery" {
		if recovery, err = h.recoveryPage(r, id.User); err != nil {
			slog.ErrorContext(ctx, "recovery page", "err", err)
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
	}
	if recovery != nil && recovery.View == "quarantine" {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		quarantine, _ = slm.ListQuarantined(ctx, h.Files.DB, page, size)
		quarantinePager["Total"] = quarantine.Total
		addPager(quarantinePager, quarantine.Page, quarantine.Pages, func(n int) string {
			return h.basePath() + "/admin?tab=recovery&view=quarantine&page=" + strconv.Itoa(n) + "&page_size=" + strconv.Itoa(quarantine.Size)
		})
	}
	leftovers, err := h.Files.LeftoverHomes(ctx)
	if err != nil {
		slog.ErrorContext(r.Context(), "list leftover homes", "err", err)
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	var pending []pendingHome
	for _, l := range leftovers {
		pending = append(pending, pendingHome{l, sizeText(l.Size)})
	}
	var perf *perfData
	if adminTab(r) == "perf" {
		if perf, err = h.perfStats(ctx); err != nil {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
	}
	oidcRows := []oidcRow{}
	for _, c := range saved {
		oidcRows = append(oidcRows, oidcRow{c, h.basePath()})
	}
	aps, _ := h.Auth.Users.AppPasswords(ctx)
	local, memberships, err := h.Auth.Users.MembershipsByUser(ctx)
	if err != nil {
		http.Error(w, "could not load group memberships", http.StatusInternalServerError)
		return
	}
	rows := make([]userRow, 0, len(us))
	for _, u := range us {
		row := userRow{User: u, Groups: map[int64]bool{}, LocalGroups: map[int64]bool{}}
		if u.Quota >= 0 {
			row.QuotaGB = strconv.FormatFloat(float64(u.Quota)/(1<<30), 'f', -1, 64)
		}
		for _, a := range aps {
			if a.UserID == u.ID {
				row.AppPasswords = append(row.AppPasswords, a)
			}
		}
		for _, gid := range memberships[u.ID] {
			row.Groups[gid] = true
		}
		for _, gid := range local[u.ID] {
			row.LocalGroups[gid] = true
		}
		rows = append(rows, row)
	}
	h.render(w, code, "admin.html", map[string]any{"Active": "admin", "Success": code < 400, "User": id.User, "Users": rows, "Groups": groups, "Mounts": mounts, "Folders": folderRows(folders, groups), "SLMPolicies": slmPolicies, "SLMPlans": slmPlans, "SLMStatus": slmStatus, "SLMStorages": slmStorages, "SLMSourceStorages": slmSourceStorages, "SLMNames": slmNames, "SLMWorker": h.SLMWorker, "SLMDrains": slmDrains, "SLMSourceMigrations": slmSourceMigrations, "Quarantine": quarantine, "QuarantinePager": quarantinePager, "Recovery": recovery, "Pending": pending, "PendingCount": pendingCount + len(pending), "BaseURL": h.BaseURL, "OIDCFile": h.OIDC, "OIDCSaved": oidcRows, "NewOIDC": oidcRow{BasePath: h.basePath()}, "Message": msg, "Tab": adminTab(r), "Scanned": scanned(r), "Rescan": h.rescan.get(), "RescanProgress": h.rescan.progress(), "Perf": perf})
}

func pathID(r *http.Request) (int64, error) {
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, errBadForm
	}
	return n, nil
}

func (h *Handler) userCreate(r *http.Request) error {
	_, err := h.Auth.Users.Create(r.Context(), r.FormValue("username"), r.FormValue("display_name"), r.FormValue("email"), r.FormValue("password"), r.FormValue("admin") != "")
	return err
}

func (h *Handler) userUpdate(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	quota, err := quotaForm(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	// Each write below commits on its own, so everything that can be refused is checked before the first one.
	var gids []int64
	for _, v := range r.Form["group"] {
		g, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return errBadForm
		}
		gids = append(gids, g)
	}
	groups, err := h.Auth.Users.Groups(ctx)
	if err != nil {
		return err
	}
	for _, g := range gids {
		if !slices.ContainsFunc(groups, func(have users.Group) bool { return have.ID == g }) {
			return users.ErrNotFound
		}
	}
	pw := r.FormValue("password")
	if pw != "" {
		if err := users.CheckNewPassword(pw); err != nil {
			return err
		}
	}
	if err := h.Auth.Users.Update(ctx, id, r.FormValue("display_name"), r.FormValue("email"), r.FormValue("admin") != "", r.FormValue("disabled") != "", quota); err != nil {
		return err
	}
	if err := h.Auth.Users.SetGroups(ctx, id, gids); err != nil {
		return err
	}
	if pw != "" {
		// A reset usually means a taken-over account: password, sessions and app passwords change in one step.
		return h.Auth.Users.ResetPassword(ctx, id, pw)
	}
	return nil
}

func (h *Handler) groupCreate(r *http.Request) error {
	_, err := h.Auth.Users.CreateGroup(r.Context(), r.FormValue("name"))
	return err
}

func (h *Handler) groupDelete(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return h.Auth.Users.DeleteGroup(r.Context(), id)
}

// mountScope reads who sees a mount. A mount hidden from users has no scope fields on screen, so an empty name there must not block saving.
func mountScope(r *http.Request) (kind, name string) {
	kind, name = r.FormValue("scope"), r.FormValue("scope_name")
	if r.FormValue("slm_only") != "" && (kind == "user" || kind == "group") && strings.TrimSpace(name) == "" {
		return "all", ""
	}
	return kind, name
}

// mountCreate adds a local or S3 mount; with "scan" ticked it reads the whole tree right away (count returned, else -1).
func (h *Handler) mountCreate(r *http.Request) (int, error) {
	var err error
	scope, scopeName := mountScope(r)
	if r.FormValue("kind") == "s3" {
		err = h.FS.AddS3Mount(r.Context(), r.FormValue("point"), vfs.S3Mount{
			Endpoint: strings.TrimSpace(r.FormValue("endpoint")), Bucket: strings.TrimSpace(r.FormValue("bucket")), Prefix: r.FormValue("prefix"),
			AccessKey: r.FormValue("access_key"), SecretKey: r.FormValue("secret_key"), Region: r.FormValue("region"),
			UseSSL: r.FormValue("use_ssl") != "", PathStyle: r.FormValue("path_style") != "",
		}, scope, scopeName, r.FormValue("read_only") != "", r.FormValue("slm_only") != "")
	} else {
		err = h.FS.AddMount(r.Context(), r.FormValue("point"), r.FormValue("root"), scope, scopeName, r.FormValue("read_only") != "", r.FormValue("slm_only") != "")
	}
	if err != nil || r.FormValue("scan") == "" {
		return -1, err
	}
	// shortcut: the new mount is the highest id; two admins adding at the same instant could scan each other's. Return the id from AddMount if that matters.
	ms, err := h.FS.Mounts(r.Context())
	if err != nil || len(ms) == 0 {
		return -1, err
	}
	newest := ms[0]
	for _, m := range ms {
		if m.ID > newest.ID {
			newest = m
		}
	}
	return h.FS.RescanMount(r.Context(), newest.ID)
}

// mountRescan reads the whole tree now, not folder by folder as users open them.
// shortcut: runs inside the request, so a huge bucket can outlast the HTTP timeout; use `ncclone mount rescan` for those.
func (h *Handler) mountRescan(r *http.Request) (int, error) {
	id, err := pathID(r)
	if err != nil {
		return -1, err
	}
	return h.FS.RescanMount(r.Context(), id)
}

func (h *Handler) mountDelete(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return h.FS.DeleteMount(r.Context(), id)
}

func (h *Handler) userDelete(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if me := h.session(r); me != nil && me.User.ID == id {
		return errors.New("you cannot delete your own account")
	}
	return h.Auth.Users.Delete(r.Context(), id)
}

func (h *Handler) appPasswordRevoke(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return h.Auth.Users.RevokeAppPassword(r.Context(), id)
}

func (h *Handler) groupRename(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return h.Auth.Users.RenameGroup(r.Context(), id, r.FormValue("name"))
}

func (h *Handler) mountUpdate(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	scope, scopeName := mountScope(r)
	return h.FS.UpdateMount(r.Context(), id, r.FormValue("point"), r.FormValue("path"), scope, scopeName, r.FormValue("read_only") != "", r.FormValue("slm_only") != "")
}

// mountKeys changes the credentials of an S3 mount; an empty field keeps the stored key.
func (h *Handler) mountKeys(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return h.FS.UpdateS3Keys(r.Context(), id, r.FormValue("access_key"), r.FormValue("secret_key"))
}

// oidcSave creates or updates a provider; an empty client secret keeps the stored one.
func (h *Handler) oidcSave(r *http.Request) error {
	ctx := r.Context()
	p := config.OIDCProvider{
		ID: strings.TrimSpace(r.FormValue("id")), Name: r.FormValue("name"), IssuerURL: strings.TrimSpace(r.FormValue("issuer_url")),
		ClientID: strings.TrimSpace(r.FormValue("client_id")), ClientSecret: r.FormValue("client_secret"),
		Scopes: strings.Fields(r.FormValue("scopes")), UsernameClaim: r.FormValue("username_claim"), DisplayNameClaim: r.FormValue("display_name_claim"),
		EmailClaim: r.FormValue("email_claim"), GroupsClaim: r.FormValue("groups_claim"), AdminClaim: r.FormValue("admin_claim"),
	}
	for _, g := range strings.Split(r.FormValue("admin_groups"), ",") {
		if g = strings.TrimSpace(g); g != "" {
			p.AdminGroups = append(p.AdminGroups, g)
		}
	}
	if slices.ContainsFunc(h.OIDC, func(f config.OIDCProvider) bool { return f.ID == p.ID }) {
		return errors.New("that provider id is defined in the config file")
	}
	if p.ClientSecret == "" {
		old, err := h.Auth.Users.OIDCProviders(ctx)
		if err != nil {
			return err
		}
		for _, o := range old {
			if o.ID == p.ID {
				p.ClientSecret = o.ClientSecret
			}
		}
	}
	if err := h.Auth.Users.SaveOIDCProvider(ctx, p); err != nil {
		return err
	}
	h.reloadOIDC(ctx)
	return nil
}

func (h *Handler) oidcDelete(r *http.Request) error {
	if err := h.Auth.Users.DeleteOIDCProvider(r.Context(), r.PathValue("id")); err != nil {
		return err
	}
	h.reloadOIDC(r.Context())
	return nil
}

// scanned reads the folder count shown after a rescan; -1 when there is none.
func scanned(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("scanned"))
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// quotaForm reads quota_gb: empty = unlimited (-1); 0 would mean "no space at all".
func quotaForm(r *http.Request) (int64, error) {
	q := r.FormValue("quota_gb")
	if q == "" {
		return -1, nil
	}
	g, err := strconv.ParseFloat(q, 64)
	if err != nil || g < 0 {
		return 0, errBadForm
	}
	return int64(g * (1 << 30)), nil
}

// folderRow is a group folder plus one access line per existing group, for the edit form.
type folderRow struct {
	vfs.GroupFolder
	QuotaGB string
	Access  []folderAccess
}

type folderAccess struct {
	ID         int64
	Name       string
	Has, Write bool
}

func folderRows(fs []vfs.GroupFolder, groups []users.Group) []folderRow {
	out := make([]folderRow, 0, len(fs))
	for _, f := range fs {
		row := folderRow{GroupFolder: f}
		if f.Quota >= 0 {
			row.QuotaGB = strconv.FormatFloat(float64(f.Quota)/(1<<30), 'f', -1, 64)
		}
		for _, g := range groups {
			a := folderAccess{ID: g.ID, Name: g.Name}
			for _, fg := range f.Groups {
				if fg.GroupID == g.ID {
					a.Has, a.Write = true, fg.Write
				}
			}
			row.Access = append(row.Access, a)
		}
		out = append(out, row)
	}
	return out
}

func (h *Handler) folderCreate(r *http.Request) error {
	quota, err := quotaForm(r)
	if err != nil {
		return err
	}
	return h.FS.AddGroupFolder(r.Context(), strings.TrimSpace(r.FormValue("name")), quota)
}

func (h *Handler) folderUpdate(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	quota, err := quotaForm(r)
	if err != nil {
		return err
	}
	groups, err := h.Auth.Users.Groups(r.Context())
	if err != nil {
		return err
	}
	var access []vfs.FolderGroup
	if r.FormValue("all_users") != "" {
		access = append(access, vfs.FolderGroup{Write: r.FormValue("all_write") != ""})
	} else {
		for _, g := range groups {
			k := strconv.FormatInt(g.ID, 10)
			if r.FormValue("g_"+k) != "" {
				access = append(access, vfs.FolderGroup{GroupID: g.ID, Write: r.FormValue("w_"+k) != ""})
			}
		}
	}
	return h.FS.UpdateGroupFolder(r.Context(), id, strings.TrimSpace(r.FormValue("name")), quota, access)
}

func (h *Handler) folderDelete(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return h.FS.DeleteGroupFolder(r.Context(), id)
}
