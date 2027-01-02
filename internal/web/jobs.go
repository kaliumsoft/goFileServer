package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

// A transfer job runs Move/Copy in the background so a large transfer blocks neither the page nor a request.
// shortcut: jobs live in memory, so a server restart forgets them (the copy itself is staged and safe); persist them if that matters.
type job struct {
	ID      string   `json:"id"`
	Op      string   `json:"op"` // "move", "copy", "delete" or "merge"
	Dest    string   `json:"dest"`
	Total   int      `json:"total"`
	Done    int      `json:"done"`
	Current string   `json:"current"`
	Items   []string `json:"items"`   // names of the items, in order; Items[Done:] are not finished yet
	Skipped int      `json:"skipped"` // items left alone because the name already existed
	// File counts and bytes over the items started so far; pending = total - done, as a file copier shows.
	Files     int64 `json:"files"`
	FilesDone int64 `json:"files_done"`
	Bytes     int64 `json:"bytes"`
	BytesDone int64 `json:"bytes_done"`
	// Speed is bytes per second, smoothed; it moves in steps because a file counts when it is finished.
	Speed     float64 `json:"speed"`
	State     string  `json:"state"` // running, done, failed
	Error     string  `json:"error,omitempty"`
	userID    int64
	cancel    context.CancelFunc
	lastT     time.Time // for the speed estimate
	lastBytes int64
	ended     time.Time
	merge     [2]int64 // the accounts of a merge; one account is in one merge at a time
}

type jobSet struct {
	mu   sync.Mutex
	jobs []*job
	sem  chan struct{}
}

const (
	maxJobItems = 1000
	maxJobsRun  = 2
	// maxJobsPerUser caps running plus queued jobs of one user, so a script cannot pile up goroutines and quota holds.
	maxJobsPerUser = 50
	finishedKeep   = time.Hour
	jobUserActive  = 20 // running + finished jobs kept per user
)

func (h *Handler) registerJobs(mux *http.ServeMux) {
	mux.HandleFunc("POST /jobs", h.jobStart)
	mux.HandleFunc("GET /jobs", h.jobList)
	mux.HandleFunc("POST /jobs/{id}/dismiss", h.jobDismiss)
	mux.HandleFunc("POST /jobs/{id}/cancel", h.jobCancel)
}

func (h *Handler) jobStart(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var in struct {
		Op    string   `json:"op"`
		Dest  string   `json:"dest"`
		Paths []string `json:"paths"`
		// All with Op "delete" deletes every item of Dest whose name contains Q (the folder's filter), not Paths.
		All bool   `json:"all"`
		Q   string `json:"q"`
		// Conflict says what to do when the name exists at the destination: skip (default), replace (files only) or rename.
		Conflict string `json:"conflict"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil || !slices.Contains([]string{"move", "copy", "delete"}, in.Op) ||
		(in.Op == "delete") != in.All || !slices.Contains([]string{"", "skip", "replace", "rename"}, in.Conflict) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	limit := maxJobItems
	if in.All {
		paths, err := h.matchingPaths(r.Context(), id.User, strings.Trim(in.Dest, "/"), strings.ToLower(strings.TrimSpace(in.Q)))
		if err != nil {
			http.Error(w, "could not list the folder", http.StatusInternalServerError)
			return
		}
		in.Paths, limit = paths, maxDeleteAll
	}
	if len(in.Paths) == 0 || len(in.Paths) > limit {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	j := &job{ID: auth.RandomToken(), Op: in.Op, Dest: strings.Trim(in.Dest, "/"), Total: len(in.Paths), State: "running", userID: id.User.ID, Items: names(in.Paths)}
	sources := in.Paths
	if in.Op == "delete" {
		sources = nil // deleting needs no space: no reservation
	}
	res, err := h.FS.Reserve(r.Context(), id.User, j.Dest, sources, in.Op == "move", in.Conflict)
	if errors.Is(err, vfs.ErrQuota) {
		http.Error(w, "Not enough space: the selected items are bigger than your free quota.", http.StatusInsufficientStorage)
		return
	} else if err != nil {
		http.Error(w, "The destination folder is not available.", http.StatusBadRequest)
		return
	}
	// not the request's context: the job outlives it. Made here, so Cancel also works while the job waits for a slot.
	base, cancel := context.WithCancel(res.With(vfs.Background(context.Background())))
	j.cancel = cancel
	snap, ok := h.jobs.add(j)
	if !ok {
		cancel()
		res.Done()
		http.Error(w, "Too many transfers in progress. Wait for some to finish, or cancel one.", http.StatusTooManyRequests)
		return
	}
	go h.jobs.run(base, h.FS, id.User, j, in.Paths, in.Conflict, res)
	writeJSON(w, snap)
}

func (s *jobSet) run(base context.Context, fs *vfs.Service, u *users.User, j *job, paths []string, conflict string, res *vfs.Reservation) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("transfer job panicked", "id", j.ID, "op", j.Op, "panic", p)
			s.update(j, func() {
				j.Current, j.ended = "", time.Now()
				j.State, j.Error = "failed", "failed unexpectedly (see the server log)"
			})
		}
	}()
	defer res.Done()
	s.mu.Lock()
	cancel := j.cancel
	s.mu.Unlock()
	defer cancel()
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-base.Done(): // cancelled while queued: the loop below starts nothing
	}
	ctx := files.WithTransferProgress(base, s.progress(j))
	var errs []string
	for _, p := range paths {
		if ctx.Err() != nil {
			break
		}
		if cur, err := fs.Users.ByID(ctx, u.ID); err != nil || cur.Disabled {
			errs = append(errs, "the account was disabled or deleted; the rest was not transferred")
			break
		}
		p = strings.Trim(p, "/")
		s.update(j, func() { j.Current = path.Base(p) })
		var size int64
		if n, err := fs.Stat(ctx, u, p); err == nil && j.Op != "delete" {
			size = n.Entry.Size
		}
		var (
			dst             string
			overwrite, skip bool
			err             error
		)
		if j.Op == "delete" { // to the trash, like the Delete button
			err = fs.Delete(ctx, u, p, vfs.Conditions{})
		} else {
			dst, overwrite, skip, err = resolveName(ctx, fs, u, j.Dest, path.Base(p), conflict)
		}
		if err == nil && !skip && j.Op != "delete" {
			if j.Op == "copy" {
				_, _, err = fs.Copy(ctx, u, p, dst, overwrite, vfs.Conditions{})
			} else {
				_, _, err = fs.Move(ctx, u, p, dst, overwrite, vfs.Conditions{})
			}
		}
		if skip {
			s.update(j, func() { j.Skipped++ })
		}
		res.Release(size) // finished, failed or skipped: the bytes are real usage now, or never will be
		if err != nil && ctx.Err() != nil {
			break // cancelled: the half-copied item was rolled back by the file layer
		}
		if err != nil {
			slog.Warn("transfer job item failed", "op", j.Op, "err", err)
			errs = append(errs, path.Base(p)+": "+reason(err))
		}
		s.update(j, func() { j.Done++ })
	}
	s.update(j, func() {
		j.Current, j.ended = "", time.Now()
		j.State = "done"
		if ctx.Err() != nil {
			j.State = "cancelled"
		}
		if len(errs) > 0 {
			j.State, j.Error = "failed", strings.Join(errs, "; ")
		}
	})
}

// startMerge copies in the background: a large home outlives the request that asked for it.
func (h *Handler) startMerge(admin int64, src, dst *users.User, provider string) error {
	base, cancel := context.WithCancel(vfs.Background(context.Background()))
	j := &job{ID: auth.RandomToken(), Op: "merge", Dest: src.Username + " into " + dst.Username, Current: src.Username,
		Total: 1, State: "running", userID: admin, merge: [2]int64{src.ID, dst.ID}, cancel: cancel, Items: []string{}}
	if _, ok := h.jobs.add(j); !ok {
		cancel()
		return errors.New("a merge of one of these accounts is already running, or too many jobs are")
	}
	go h.jobs.runMerge(base, j, func(ctx context.Context) error { return h.Auth.Users.MergeOIDC(ctx, src, dst, provider) })
	return nil
}

func (s *jobSet) runMerge(base context.Context, j *job, merge func(context.Context) error) {
	var err error
	defer func() {
		if p := recover(); p != nil {
			slog.Error("account merge panicked", "id", j.ID, "panic", p)
			err = errors.New("panic")
		}
		s.update(j, func() {
			j.Current, j.ended = "", time.Now()
			switch {
			case err == nil:
				j.State, j.Done = "done", 1
			case base.Err() != nil:
				j.State = "cancelled"
			case errors.Is(err, users.ErrMergeConflict), errors.Is(err, users.ErrMergeQuota):
				j.State, j.Error = "failed", err.Error()
			default:
				slog.Warn("account merge failed", "err", err)
				j.State, j.Error = "failed", reason(err)
			}
		})
		j.cancel()
	}()
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-base.Done():
		err = base.Err()
		return
	}
	err = merge(files.WithTransferProgress(base, s.progress(j)))
}

func (s *jobSet) progress(j *job) func(n, b int64, total bool) {
	return func(n, b int64, total bool) {
		s.update(j, func() {
			if total {
				j.Files, j.Bytes = j.Files+n, j.Bytes+b
			} else {
				j.FilesDone, j.BytesDone = j.FilesDone+n, j.BytesDone+b
				j.measure(time.Now())
			}
		})
	}
}

// measure updates the smoothed speed at most once a second (caller holds the lock).
func (j *job) measure(now time.Time) {
	if j.lastT.IsZero() {
		j.lastT, j.lastBytes = now, j.BytesDone
		return
	}
	if dt := now.Sub(j.lastT).Seconds(); dt >= 1 {
		inst := float64(j.BytesDone-j.lastBytes) / dt
		if j.Speed == 0 {
			j.Speed = inst
		} else {
			j.Speed = 0.6*j.Speed + 0.4*inst
		}
		j.lastT, j.lastBytes = now, j.BytesDone
	}
}

func names(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = path.Base(strings.Trim(p, "/"))
	}
	return out
}

// resolveName applies the conflict policy to one item: the destination path to use, whether it replaces a file,
// or that the item is skipped. A folder is never replaced (that would delete what is in it); it is skipped.
func resolveName(ctx context.Context, fs *vfs.Service, u *users.User, dir, name, conflict string) (dst string, overwrite, skip bool, err error) {
	dst = path.Join(dir, name)
	old, err := fs.Stat(ctx, u, dst)
	if errors.Is(err, files.ErrNotExist) {
		return dst, false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	switch conflict {
	case "replace":
		if !old.Entry.IsDir {
			return dst, true, false, nil
		}
	case "rename":
		ext := path.Ext(name)
		if old.Entry.IsDir {
			ext = ""
		}
		stem := strings.TrimSuffix(name, ext)
		for i := 2; i < 1000; i++ {
			cand := path.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
			if _, err := fs.Stat(ctx, u, cand); errors.Is(err, files.ErrNotExist) {
				return cand, false, false, nil
			}
		}
		return "", false, false, errors.New("no free name found")
	}
	return dst, false, true, nil
}

// reason is the user-facing text of a failed file operation; only our own wrapped reasons carry detail. Anything else can
// name servers, buckets and paths, so the caller logs it and the user reads the text of the known error it wraps, if any.
func reason(err error) string {
	if m := files.UserMessage(err); m != "" {
		return m
	}
	if errors.Is(err, vfs.ErrPrecondition) {
		return "an item with this name already exists at the destination"
	}
	for _, known := range []error{vfs.ErrQuota, vfs.ErrForbidden, vfs.ErrLocked, files.ErrNotExist, files.ErrExist} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "failed (see the server log)"
}

func (h *Handler) jobList(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	writeJSON(w, h.jobs.forUser(id.User.ID))
}

func (h *Handler) jobDismiss(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	h.jobs.dismiss(id.User.ID, r.PathValue("id"))
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) jobCancel(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	h.jobs.mu.Lock()
	for _, j := range h.jobs.jobs {
		if j.ID == r.PathValue("id") && j.userID == id.User.ID && j.State == "running" && j.cancel != nil {
			j.cancel()
		}
	}
	h.jobs.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// add stores j unless its user already has maxJobsPerUser running or waiting jobs. Count and add share one lock.
func (s *jobSet) add(j *job) (job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sem == nil {
		s.sem = make(chan struct{}, maxJobsRun)
	}
	n := 0
	for _, o := range s.jobs {
		if o.userID == j.userID && o.State == "running" {
			n++
		}
		if j.Op == "merge" && o.Op == "merge" && o.State == "running" &&
			(slices.Contains(o.merge[:], j.merge[0]) || slices.Contains(o.merge[:], j.merge[1])) {
			return job{}, false
		}
	}
	if n >= maxJobsPerUser {
		return job{}, false
	}
	s.jobs = append(s.jobs, j)
	return *j, true
}

func (s *jobSet) update(j *job, f func()) {
	s.mu.Lock()
	f()
	s.mu.Unlock()
}

// forUser returns the user's jobs, newest last, and forgets old finished ones.
func (s *jobSet) forUser(uid int64) []job {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep, out := s.jobs[:0], []job{}
	for _, j := range s.jobs {
		if j.State != "running" && time.Since(j.ended) > finishedKeep {
			continue
		}
		keep = append(keep, j)
		if j.userID == uid {
			out = append(out, *j)
		}
	}
	s.jobs = keep
	if len(out) > jobUserActive {
		out = out[len(out)-jobUserActive:]
	}
	return out
}

// running copies every user's unfinished transfers, including those waiting for a slot.
func (s *jobSet) running() []job {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []job
	for _, j := range s.jobs {
		if j.State == "running" {
			out = append(out, *j)
		}
	}
	return out
}

func (s *jobSet) dismiss(uid int64, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, j := range s.jobs {
		if j.ID == id && j.userID == uid && j.State != "running" {
			s.jobs = append(s.jobs[:i], s.jobs[i+1:]...)
			return
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}
