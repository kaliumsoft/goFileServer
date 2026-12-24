package slm

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// Watch only local sources of live mirrors.
func (w Worker) localSources(ctx context.Context) (map[int64]string, error) {
	live, err := liveMirrors(ctx, w.Queue.DB)
	if err != nil {
		return nil, err
	}
	roots := map[int64]string{}
	for _, p := range live {
		// A live mirror runs on the settings it was approved with, so its sources come from those, not the current edit.
		rows, err := w.Queue.DB.Query(ctx, `SELECT s.id,s.config FROM storages s
 WHERE s.kind='local' AND NOT s.slm_only
 AND (EXISTS(SELECT 1 FROM mounts WHERE storage_id=s.id)
 OR EXISTS(SELECT 1 FROM users WHERE home_storage_id=s.id)
 OR EXISTS(SELECT 1 FROM group_folders WHERE storage_id=s.id))
 AND (? OR (? AND s.id=?) OR (? AND EXISTS(SELECT 1 FROM users WHERE home_storage_id=s.id)))`,
			p.SourceScope == "any", p.SourceScope == "storage", p.StorageID, p.SourceScope == "home")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var raw string
			if err := rows.Scan(&id, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			var cfg struct{ Root string }
			if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
				rows.Close()
				return nil, err
			}
			if cfg.Root == "" {
				continue
			}
			if !filepath.IsAbs(cfg.Root) {
				cfg.Root = filepath.Join(w.Files.DataDir, cfg.Root)
			}
			absolute, err := filepath.Abs(cfg.Root)
			if err != nil {
				rows.Close()
				return nil, err
			}
			roots[id] = absolute
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return roots, nil
}

func watchTree(ctx context.Context, watch *fsnotify.Watcher, root string) {
	err := filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() == storage.Internal {
			return filepath.SkipDir
		}
		return watch.Add(name)
	})
	if err != nil && ctx.Err() == nil && !errors.Is(err, fs.ErrNotExist) {
		slog.WarnContext(ctx, "mirror directory watch", "path", root, "err", err)
	}
}

func (w Worker) watchLocal(ctx context.Context) {
	var watch *fsnotify.Watcher
	var events <-chan fsnotify.Event
	var failures <-chan error
	var roots map[int64]string
	var byRoot map[string][]int64
	defer func() {
		if watch != nil {
			watch.Close()
		}
	}()
	refresh := func() {
		next, err := w.localSources(ctx)
		if err != nil {
			slog.WarnContext(ctx, "mirror watch sources", "err", err)
			return
		}
		if maps.Equal(next, roots) {
			return
		}
		replacement, err := fsnotify.NewWatcher()
		if err != nil {
			slog.WarnContext(ctx, "mirror watcher", "err", err)
			return
		}
		if watch != nil {
			watch.Close()
		}
		roots, watch = next, replacement
		events, failures = watch.Events, watch.Errors
		byRoot = map[string][]int64{}
		for id, root := range roots {
			byRoot[root] = append(byRoot[root], id)
		}
		for root := range byRoot {
			watchTree(ctx, watch, root)
		}
	}
	refresh()
	reload := time.NewTicker(5 * time.Second)
	defer reload.Stop()
	flush := time.NewTicker(100 * time.Millisecond)
	defer flush.Stop()
	type pendingWrite struct {
		until   time.Time
		written bool
	}
	pending := map[files.Change]pendingWrite{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-reload.C:
			refresh()
		case err, ok := <-failures:
			if !ok {
				return
			}
			slog.WarnContext(ctx, "mirror filesystem events", "err", err)
		case event, ok := <-events:
			if !ok {
				return
			}
			if !event.Has(fsnotify.Create | fsnotify.Write | fsnotify.Rename | fsnotify.Remove) {
				continue
			}
			for dir := filepath.Dir(event.Name); ; dir = filepath.Dir(dir) {
				for _, id := range byRoot[dir] {
					root := roots[id]
					rel, err := filepath.Rel(root, event.Name)
					if err != nil || !filepath.IsLocal(rel) || rel == "." {
						continue
					}
					name := filepath.ToSlash(rel)
					if name == storage.Internal || strings.HasPrefix(name, storage.Internal+"/") {
						continue
					}
					c := files.Change{StorageID: id, Path: name}
					if event.Has(fsnotify.Create) {
						info, err := os.Lstat(event.Name)
						if err == nil && info.IsDir() {
							watchTree(ctx, watch, event.Name)
						}
					}
					pending[c] = pendingWrite{time.Now().Add(400 * time.Millisecond), pending[c].written || event.Has(fsnotify.Write)}
				}
				if filepath.Dir(dir) == dir {
					break
				}
			}
		case now := <-flush.C:
			for c, p := range pending {
				if now.Before(p.until) {
					continue
				}
				delete(pending, c)
				root, ok := roots[c.StorageID]
				if !ok {
					continue
				}
				info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(c.Path)))
				if err == nil && !info.IsDir() && !info.Mode().IsRegular() {
					continue
				}
				c.Directory = err == nil && info.IsDir()
				if err := w.Files.RefreshLocal(ctx, c, p.written); err != nil {
					if !errors.Is(err, files.ErrNotExist) && !errors.Is(err, fs.ErrNotExist) {
						slog.WarnContext(ctx, "refresh mirror source", "err", err)
					}
					continue
				}
				select {
				case w.Files.Changes <- c:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

func (w Worker) processChanges(ctx context.Context, wake, follow chan<- struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-w.Files.Changes:
			if w.renamedFile(ctx, c) {
				select {
				case follow <- struct{}{}:
				default:
				}
			}
			policies, err := liveMirrors(ctx, w.Queue.DB)
			if err != nil {
				slog.WarnContext(ctx, "mirror event policies", "err", err)
				continue
			}
			for _, p := range policies {
				if p.SourceScope == "storage" && p.StorageID != c.StorageID {
					continue
				}
				var cursor int64
				for {
					cursor, err = scanPage(ctx, w.Queue.DB, p, &c, cursor)
					if err != nil {
						slog.WarnContext(ctx, "mirror change", "policy", p.ID, "err", err)
						break
					}
					select {
					case wake <- struct{}{}:
					default:
					}
					if cursor == 0 {
						break
					}
				}
			}
		}
	}
}
