package web

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"ncclone/internal/vfs"
)

// rescanState is the one "rescan all mounts" run of this process; its status text is shown on the Mounts tab.
type rescanState struct {
	mu     sync.Mutex
	status string // "" never run, "Running", then the result

	at      vfs.RescanProgress
	indexed int // files in the index when the run started: a rough total
	started time.Time
}

// progress describes a running rescan; "" before the first folder and after the run.
func (s *rescanState) progress() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status != "Running" || s.at.Mount == 0 {
		return ""
	}
	return fmt.Sprintf("mount %d of %d, %s/%s · %d folders and %d files read (%d files indexed at start) · %s",
		s.at.Mount, s.at.Mounts, s.at.Point, s.at.Dir, s.at.Folders, s.at.Files, s.indexed, time.Since(s.started).Round(time.Second))
}

func (s *rescanState) get() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *rescanState) set(status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

// mountRescanAll starts reading every mount in the background; a second request while it runs does nothing.
func (h *Handler) mountRescanAll(r *http.Request) error {
	var indexed int
	if err := h.FS.Files.DB.QueryRow(r.Context(), `SELECT COUNT(*) FROM filecache f JOIN mounts m ON m.storage_id = f.storage_id
		WHERE m.folder_id IS NULL AND NOT f.is_dir`).Scan(&indexed); err != nil {
		return err
	}
	s := &h.rescan
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == "Running" {
		return nil
	}
	s.status = "Running"
	s.at, s.indexed, s.started = vfs.RescanProgress{}, indexed, time.Now()
	go func() {
		defer func() {
			if p := recover(); p != nil {
				slog.ErrorContext(r.Context(), "rescan all mounts panicked", "panic", p)
				s.set("Failed, see the server log")
			}
		}()
		// Not the request's context: the rescan outlives it. Each folder commits on its own, so a shutdown is safe.
		n, err := h.FS.RescanAll(vfs.Background(context.Background()), func(at vfs.RescanProgress) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.at = at
		})
		if err != nil {
			slog.WarnContext(r.Context(), "rescan all mounts", "folders", n, "err", err)
			s.set(fmt.Sprintf("Failed after %d folders: %v", n, err))
			return
		}
		slog.InfoContext(r.Context(), "rescan all mounts finished", "folders", n)
		s.set(fmt.Sprintf("Finished, folders read: %d", n))
	}()
	return nil
}
