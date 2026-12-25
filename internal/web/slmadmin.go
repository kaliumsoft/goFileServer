package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"ncclone/internal/auth"
	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/logs"
	"ncclone/internal/slm"
)

// slmCleanup names a destination removed by a policy save whose retained copies the admin chose to delete.
type slmCleanup struct {
	storageID int64
	prefix    string
}

type slmPolicyInput struct {
	Destinations      []slm.Destination `json:"destinations"`
	ID                int64             `json:"id"`
	Action            string            `json:"action"`
	SourceScope       string            `json:"source_scope"`
	Priority          int               `json:"priority"`
	StorageID         int64             `json:"storage_id"`
	DestinationPrefix string            `json:"destination_prefix"`
	DestinationID     int64             `json:"destination_storage_id"`
	PathPrefix        string            `json:"path_prefix"`
	Glob              string            `json:"glob"`
	SizeGTE           int64             `json:"size_gte"`
	MinimumCopies     int               `json:"minimum_copies"`
	GraceDays         int               `json:"grace_days"`
	TrashDays         *int              `json:"trash_days"` // absent = 30 when new, unchanged when edited
	AutoRecover       bool              `json:"auto_recover"`
}

func (h *Handler) registerSLMAdmin(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/slm/policies", h.slmPoliciesAPI)
	mux.HandleFunc("GET /api/admin/slm/policies/{id}", h.slmPolicyJSONAPI)
	mux.HandleFunc("POST /api/admin/slm/policies", h.slmPolicySaveAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}", h.slmPolicySaveAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/cleanup", h.slmDestinationCleanup)
	mux.HandleFunc("GET /api/admin/slm/policies/{id}/drains/preview", h.slmTierDrainPreviewAPI)
	mux.HandleFunc("GET /api/admin/slm/drains", h.slmTierDrainsAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/drains", h.slmTierDrainStartAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/drains/{drainID}/retry", h.slmTierDrainRetryAPI)
	mux.HandleFunc("GET /api/admin/slm/source-migrations", h.slmTierSourceMigrationsAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/source-migrations", h.slmTierSourceMigrationStartAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/source-migrations/{migrationID}/retry", h.slmTierSourceMigrationRetryAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/toggle", h.slmPolicyToggleAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/delete", h.slmPolicyDeleteAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/break", h.slmPolicyBreakAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/keep-files", h.slmPolicyKeepFilesAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/purge", h.slmPolicyPurgeAPI)
	mux.HandleFunc("POST /api/admin/slm/policies/{id}/simulate", h.slmPolicySimulateAPI)
	mux.HandleFunc("POST /api/admin/slm/plans", h.slmPlanAPI)
	mux.HandleFunc("GET /api/admin/slm/plans/{id}/policy", h.slmPlanPolicyAPI)
	mux.HandleFunc("POST /api/admin/slm/plans/{id}/approve", h.slmPlanApproveAPI)
	mux.HandleFunc("POST /api/admin/slm/plans/{id}/delete", h.slmPlanDeleteAPI)
	mux.HandleFunc("POST /api/admin/slm/quarantine/repair", h.slmQuarantineRepairAPI)
	mux.HandleFunc("POST /api/admin/slm/quarantine/{id}/discard", h.slmQuarantineDiscardAPI)
	mux.HandleFunc("POST /api/admin/slm/quarantine/tier/restore", h.slmQuarantineTierAPI(slm.Worker.RestoreTierCopy))
	mux.HandleFunc("POST /api/admin/slm/quarantine/tier/discard", h.slmQuarantineTierAPI(slm.Worker.DiscardTierCopy))
}

// slmQuarantineTierAPI runs act on every listed quarantined tier copy and answers with a result per row.
func (h *Handler) slmQuarantineTierAPI(act func(slm.Worker, context.Context, int64) error) http.HandlerFunc {
	type result struct {
		ID    int64  `json:"id"`
		OK    bool   `json:"ok"`
		Error string `json:"error,omitempty"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := h.slmAdmin(w, r, true); !ok {
			return
		}
		var ids []int64
		// 500 is the most one request takes. admin.js sends a larger selection in several requests.
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&ids); err != nil || len(ids) == 0 || len(ids) > 500 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		worker := slm.Worker{Queue: slm.Queue{DB: h.Files.DB}, Files: h.Files}
		out := make([]result, len(ids))
		for i, id := range ids {
			out[i] = result{ID: id, OK: true}
			if err := act(worker, r.Context(), id); err != nil {
				slog.WarnContext(r.Context(), "quarantined tier copy action failed", append(logs.Actor(r.Context()), "copy", id, "path", r.URL.Path, "err", err)...)
				out[i].OK, out[i].Error = false, err.Error()
			}
		}
		writeJSON(w, out)
	}
}

func (h *Handler) slmTierSourceMigrationsAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, false); !ok {
		return
	}
	migrations, err := slm.ListTierSourceMigrations(r.Context(), h.Files.DB)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, migrations)
}

func (h *Handler) slmTierSourceMigrationStartAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	policyID, err := pathID(r)
	if err != nil || r.ParseForm() != nil || r.FormValue("confirm") != "migrate" {
		http.Error(w, "source migration confirmation required", http.StatusBadRequest)
		return
	}
	revision, err := strconv.ParseInt(r.FormValue("policy_revision"), 10, 64)
	if err != nil || revision <= 0 {
		http.Error(w, "bad policy revision", http.StatusBadRequest)
		return
	}
	if _, err := slm.StartTierSourceMigration(r.Context(), h.Files.DB, policyID, revision); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmTierSourceMigrationRetryAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	if _, err := pathID(r); err != nil {
		http.Error(w, "bad policy", http.StatusBadRequest)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("migrationID"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "bad source migration", http.StatusBadRequest)
		return
	}
	if err := slm.RetryTierSourceMigration(r.Context(), h.Files.DB, id); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmTierDrainsAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, false); !ok {
		return
	}
	drains, err := slm.ListTierDrains(r.Context(), h.Files.DB)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, drains)
}

func (h *Handler) slmTierDrainPreviewAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, false); !ok {
		return
	}
	policyID, err := pathID(r)
	if err != nil {
		http.Error(w, "bad policy", http.StatusBadRequest)
		return
	}
	sourceID, e1 := strconv.ParseInt(r.URL.Query().Get("source_storage_id"), 10, 64)
	targetID, e2 := strconv.ParseInt(r.URL.Query().Get("target_storage_id"), 10, 64)
	if e1 != nil || e2 != nil || sourceID <= 0 || targetID < 0 {
		http.Error(w, "choose a source and adjacent destination", http.StatusBadRequest)
		return
	}
	preview, err := slm.PreviewTierDrain(r.Context(), h.Files.DB, policyID, sourceID, targetID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	writeJSON(w, preview)
}

func (h *Handler) slmTierDrainStartAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	policyID, err := pathID(r)
	if err != nil || r.ParseForm() != nil || r.FormValue("confirm") != "drain" {
		http.Error(w, "drain confirmation required", http.StatusBadRequest)
		return
	}
	sourceID, e1 := strconv.ParseInt(r.FormValue("source_storage_id"), 10, 64)
	targetID, e2 := strconv.ParseInt(r.FormValue("target_storage_id"), 10, 64)
	revision, e3 := strconv.ParseInt(r.FormValue("policy_revision"), 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || sourceID <= 0 || targetID < 0 || revision <= 0 {
		http.Error(w, "bad drain route", http.StatusBadRequest)
		return
	}
	if _, err := slm.StartTierDrainAtRevision(r.Context(), h.Files.DB, policyID, sourceID, targetID, revision); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmTierDrainRetryAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	if _, err := pathID(r); err != nil {
		http.Error(w, "bad policy", http.StatusBadRequest)
		return
	}
	drainID, err := strconv.ParseInt(r.PathValue("drainID"), 10, 64)
	if err != nil || drainID <= 0 {
		http.Error(w, "bad drain", http.StatusBadRequest)
		return
	}
	if err := slm.RetryTierDrain(r.Context(), h.Files.DB, drainID); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmDestinationCleanup(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil || r.ParseForm() != nil || r.PostForm.Get("confirm") != "cleanup" || !r.PostForm.Has("prefix") {
		http.Error(w, "destination and confirmation required", http.StatusBadRequest)
		return
	}
	sid, err := strconv.ParseInt(r.PostForm.Get("storage_id"), 10, 64)
	if err != nil || sid <= 0 {
		http.Error(w, "invalid storage", http.StatusBadRequest)
		return
	}
	if err := slm.CleanupDestination(r.Context(), h.Files.DB, id, sid, r.PostForm.Get("prefix")); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

// slmQuarantineRepairAPI requeues repairs for every quarantined replica whose file still has a source.
func (h *Handler) slmQuarantineRepairAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	if err := (slm.Queue{DB: h.Files.DB}).RepairQuarantined(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=quarantine", http.StatusSeeOther)
}

// slmQuarantineDiscardAPI takes one quarantined replica out of the mirror count. Its bytes stay on the storage.
func (h *Handler) slmQuarantineDiscardAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := slm.DiscardCopy(r.Context(), h.Files.DB, id); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=quarantine", http.StatusSeeOther)
}

func (h *Handler) slmPolicyBreakAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil || r.FormValue("confirm") != "break" {
		http.Error(w, "confirmation required", http.StatusBadRequest)
		return
	}
	if err := slm.BreakMirror(r.Context(), h.Files.DB, id, true); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmPolicyPurgeAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := slm.PurgePolicy(r.Context(), h.Files.DB, id); err != nil {
		if errors.Is(err, slm.ErrPolicyNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmPolicyKeepFilesAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := slm.DeleteMirrorKeepFiles(r.Context(), h.Files.DB, id); err != nil {
		if errors.Is(err, slm.ErrPolicyNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmPolicyToggleAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var enabled bool
	if err := h.Files.DB.QueryRow(r.Context(), `SELECT enabled FROM slm_policies WHERE id = ?`, id).Scan(&enabled); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := slm.SetPolicyEnabled(r.Context(), h.Files.DB, id, !enabled); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmPolicyDeleteAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if r.FormValue("delete_mirrors") == "1" {
		if r.FormValue("confirm") != "delete_mirrors" {
			http.Error(w, "confirmation required", http.StatusBadRequest)
			return
		}
		if err := slm.QueueMirrorDeletion(r.Context(), h.Files.DB, id, true); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if _, err := h.Files.DB.Exec(r.Context(), `DELETE FROM slm_plans WHERE policy_id = ?`, id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
		return
	}
	if err := slm.DeletePolicy(r.Context(), h.Files.DB, id); err != nil {
		if errors.Is(err, slm.ErrPolicyNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmAdmin(w http.ResponseWriter, r *http.Request, write bool) (*auth.Identity, bool) {
	id := h.session(r)
	if id == nil || !id.User.IsAdmin || (write && !h.Auth.SameOrigin(r)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil, false
	}
	return id, true
}

func (h *Handler) slmPoliciesAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, false); !ok {
		return
	}
	policies, err := slm.ListPolicies(r.Context(), h.Files.DB)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, policies)
}

// slmPlanPolicyAPI returns the policy snapshot taken when the plan was created.
func (h *Handler) slmPlanPolicyAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, false); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	snapshot, err := slm.PlanPolicyJSON(r.Context(), h.Files.DB, id)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "plan not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	if snapshot == "" {
		http.Error(w, "no policy snapshot: this run was created by an older version", http.StatusNotFound)
		return
	}
	writeJSON(w, json.RawMessage(snapshot))
}

// slmPolicyJSONAPI returns one policy as JSON, including disabled and deleted ones, so two policies can be compared.
func (h *Handler) slmPolicyJSONAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, false); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	p, err := slm.LoadPolicy(r.Context(), h.Files.DB, id)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "policy not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, p)
}

func (h *Handler) slmPolicySaveAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	var in slmPolicyInput
	var cleanup []slmCleanup
	if r.PathValue("id") != "" {
		in.ID, _ = pathID(r)
	}
	jsonRequest := strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")
	if jsonRequest {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
	} else {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		in.Action = r.FormValue("action")
		in.SourceScope = r.FormValue("source_scope")
		in.PathPrefix = r.FormValue("path_prefix")
		in.DestinationPrefix = r.FormValue("destination_prefix")
		in.Glob = r.FormValue("glob")
		in.StorageID, _ = strconv.ParseInt(r.FormValue("storage_id"), 10, 64)
		in.DestinationID, _ = strconv.ParseInt(r.FormValue("destination_storage_id"), 10, 64)
		in.Priority, _ = strconv.Atoi(r.FormValue("priority"))
		in.SizeGTE, _ = strconv.ParseInt(r.FormValue("size_gte"), 10, 64)
		in.MinimumCopies, _ = strconv.Atoi(r.FormValue("minimum_copies"))
		in.GraceDays, _ = strconv.Atoi(r.FormValue("grace_days"))
		if v, err := strconv.Atoi(r.FormValue("trash_days")); err == nil {
			in.TrashDays = &v
		}
		if (in.Action == "mirror" || in.Action == "tier") && (r.PostForm.Has("destination_role") || len(r.PostForm["destination_storage_id"]) > 1) {
			ids, prefixes, roles, idle := r.PostForm["destination_storage_id"], r.PostForm["destination_prefix"], r.PostForm["destination_role"], r.PostForm["destination_idle_days"]
			if len(ids) != len(prefixes) || in.Action == "mirror" && len(ids) != len(roles) || in.Action == "tier" && len(ids) != len(idle) {
				http.Error(w, "incomplete destinations", http.StatusBadRequest)
				return
			}
			for i, raw := range ids {
				id, err := strconv.ParseInt(raw, 10, 64)
				if err != nil {
					http.Error(w, "invalid destination storage", http.StatusBadRequest)
					return
				}
				dst := slm.Destination{StorageID: id, Prefix: prefixes[i], Priority: i + 1}
				if in.Action == "mirror" {
					dst.Role = roles[i]
				} else if dst.IdleDays, err = strconv.Atoi(idle[i]); err != nil {
					http.Error(w, "invalid destination idle days", http.StatusBadRequest)
					return
				}
				in.Destinations = append(in.Destinations, dst)
			}
		}
		in.AutoRecover = r.FormValue("auto_recover") != ""
		cleanupIDs, cleanupPrefixes := r.PostForm["cleanup_storage_id"], r.PostForm["cleanup_prefix"]
		if len(cleanupIDs) != len(cleanupPrefixes) {
			http.Error(w, "incomplete cleanup", http.StatusBadRequest)
			return
		}
		for i, raw := range cleanupIDs {
			sid, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || sid <= 0 {
				http.Error(w, "invalid cleanup storage", http.StatusBadRequest)
				return
			}
			for _, kept := range in.Destinations {
				if kept.StorageID == sid && kept.Prefix == cleanupPrefixes[i] {
					http.Error(w, "destination is still configured", http.StatusBadRequest)
					return
				}
			}
			cleanup = append(cleanup, slmCleanup{storageID: sid, prefix: cleanupPrefixes[i]})
		}
	}
	if in.Action == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if in.Destinations != nil && (in.Action != "mirror" && in.Action != "tier" || len(in.Destinations) == 0) {
		http.Error(w, "expected mirror or tier destinations", http.StatusBadRequest)
		return
	}
	if (in.Action == "mirror" || in.Action == "tier") && in.DestinationID == 0 && len(in.Destinations) == 0 {
		http.Error(w, "destination storage is required for mirror and tier policies", http.StatusBadRequest)
		return
	}
	trashDays := 30
	if in.TrashDays != nil {
		trashDays = *in.TrashDays
	} else if in.ID != 0 { // an edit that does not say keeps what is set
		old, err := slm.LoadPolicy(r.Context(), h.Files.DB, in.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		trashDays = old.TrashDays
	}
	p, err := slm.SavePolicy(r.Context(), h.Files.DB, slm.Policy{TrashDays: trashDays, Destinations: in.Destinations, ID: in.ID, Action: in.Action, SourceScope: in.SourceScope, Priority: in.Priority, StorageID: in.StorageID, DestinationID: in.DestinationID, DestinationPrefix: in.DestinationPrefix, PathPrefix: in.PathPrefix, Glob: in.Glob, SizeGTE: in.SizeGTE, MinimumCopies: in.MinimumCopies, GraceDays: in.GraceDays, AutoRecover: in.AutoRecover})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for _, c := range cleanup {
		if err := slm.CleanupDestination(r.Context(), h.Files.DB, p.ID, c.storageID, c.prefix); err != nil {
			http.Error(w, "policy saved; cleanup refused: "+err.Error(), http.StatusConflict)
			return
		}
	}
	if !jsonRequest {
		http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
		return
	}
	writeJSON(w, p)
}

func (h *Handler) slmPlanDeleteAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.slmAdmin(w, r, true); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var approved sql.NullInt64
	if err := h.Files.DB.QueryRow(r.Context(), `SELECT approved_at FROM slm_plans WHERE id = ?`, id).Scan(&approved); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_ = approved // Approved previews can be removed when an administrator retires the policy.
	if err := slm.DeletePlan(r.Context(), h.Files.DB, id); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, slm.ErrPlanLive) {
			code = http.StatusConflict
		}
		http.Error(w, err.Error(), code)
		return
	}
	http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
}

func (h *Handler) slmPlanAPI(w http.ResponseWriter, r *http.Request) {
	id, ok := h.slmAdmin(w, r, true)
	if !ok {
		return
	}
	var in struct {
		PolicyID int64 `json:"policy_id"`
	}
	jsonRequest := r.Header.Get("Content-Type") == "application/json"
	if jsonRequest {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
	} else {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		in.PolicyID, _ = strconv.ParseInt(r.FormValue("policy_id"), 10, 64)
	}
	if in.PolicyID == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	p, err := slm.LoadPolicy(r.Context(), h.Files.DB, in.PolicyID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entries, err := slmAdminEntries(r, h.Files.DB)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	plan, err := slm.CreatePlan(r.Context(), h.Files.DB, p, entries)
	if err != nil {
		if !jsonRequest {
			h.renderAdmin(w, r, id, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !jsonRequest {
		http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
		return
	}
	writeJSON(w, plan)
}

func (h *Handler) slmPlanApproveAPI(w http.ResponseWriter, r *http.Request) {
	id, ok := h.slmAdmin(w, r, true)
	if !ok {
		return
	}
	planID, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var policyID int64
	if err := h.Files.DB.QueryRow(r.Context(), `SELECT policy_id FROM slm_plans WHERE id = ?`, planID).Scan(&policyID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p, err := slm.LoadPolicy(r.Context(), h.Files.DB, policyID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entries, err := slmAdminEntries(r, h.Files.DB)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	if err := slm.ApprovePlan(r.Context(), h.Files.DB, planID, p, entries, id.User.ID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := slm.EnqueueApprovedPlan(r.Context(), h.Files.DB, planID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("Content-Type") != "application/json" {
		http.Redirect(w, r, h.basePath()+"/admin?tab=slm", http.StatusSeeOther)
		return
	}
	writeJSON(w, map[string]any{"approved": true, "plan_id": planID})
}

func slmAdminEntries(r *http.Request, d *db.DB) ([]files.Entry, error) {
	rows, err := d.Query(r.Context(), `SELECT id, storage_id, path, is_dir, size FROM filecache WHERE is_dir = FALSE ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []files.Entry
	for rows.Next() {
		var e files.Entry
		if err := rows.Scan(&e.ID, &e.StorageID, &e.Path, &e.IsDir, &e.Size); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// slmPolicySimulateAPI shows what a policy job would match. It reads only: no plan row, no job, no copy.
func (h *Handler) slmPolicySimulateAPI(w http.ResponseWriter, r *http.Request) {
	id, ok := h.slmAdmin(w, r, true)
	if !ok {
		return
	}
	policyID, err := pathID(r)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	p, err := slm.LoadPolicy(r.Context(), h.Files.DB, policyID)
	if err != nil {
		h.renderAdmin(w, r, id, err.Error(), http.StatusBadRequest)
		return
	}
	entries, err := slmAdminEntries(r, h.Files.DB)
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	sizes := make(map[int64]int64, len(entries))
	for _, e := range entries {
		sizes[e.ID] = e.Size
	}
	plan, err := slm.BuildPinnedPlan(r.Context(), h.Files.DB, p, entries)
	if err != nil {
		h.renderAdmin(w, r, id, err.Error(), http.StatusBadRequest)
		return
	}
	var bytes int64
	for _, d := range plan.Decisions {
		bytes += sizes[d.EntryID]
	}
	msg := fmt.Sprintf("Simulated job for policy #%d: %d files match, %d bytes. Nothing was saved or changed.", policyID, len(plan.Decisions), bytes)
	h.renderAdmin(w, r, id, msg, http.StatusOK)
}
