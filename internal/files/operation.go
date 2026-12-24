package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

type operationDetails struct {
	Phase       string `json:"phase"`
	ViewPath    string `json:"view_path,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	BackupPath  string `json:"backup_path,omitempty"`
	Old         *Entry `json:"old,omitempty"`
	TrashID     int64  `json:"trash_id,omitempty"`
	VersionID   int64  `json:"version_id,omitempty"`
	NewID       int64  `json:"new_id,omitempty"`
}

type operation struct {
	ID, Kind         string
	FileID           int64
	SrcSID, DstSID   int64
	SrcPath, DstPath string
	ActorID          int64
	CreatedAt        int64
	Details          operationDetails
}

func (o operation) stage() string { return storage.Internal + "/tmp/" + o.ID + "/new" }

func (s *Service) beginOperation(ctx context.Context, o *operation) error {
	if o.ID == "" {
		o.ID = randHex(16)
	}
	o.CreatedAt = time.Now().Unix()
	b, err := json.Marshal(o.Details)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO file_operations
		(id, kind, file_id, src_storage_id, src_path, dst_storage_id, dst_path, actor_id, created_at, details)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		o.ID, o.Kind, o.FileID, o.SrcSID, o.SrcPath, o.DstSID, o.DstPath, o.ActorID, o.CreatedAt, string(b))
	return err
}

// startOperation journals o and counts it as running in this process until end is called.
func (s *Service) startOperation(ctx context.Context, o *operation) (end func(), err error) {
	if o.ID == "" {
		o.ID = randHex(16)
	}
	id := o.ID
	s.busyMu.Lock()
	if s.busy == nil {
		s.busy = map[string]operation{}
	}
	s.busy[id] = *o
	s.busyMu.Unlock()
	end = func() {
		s.busyMu.Lock()
		defer s.busyMu.Unlock()
		delete(s.busy, id)
	}
	if err := s.beginOperation(ctx, o); err != nil {
		end()
		return nil, err
	}
	return end, nil
}

// busyPaths lists the paths of storage sid that running operations change; a plain copy leaves its source alone.
func (s *Service) busyPaths(sid int64) []string {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	var out []string
	for _, o := range s.busy {
		if o.SrcSID == sid && o.Kind != "copy" {
			out = append(out, o.SrcPath)
		}
		if o.DstSID == sid {
			out = append(out, o.DstPath)
		}
	}
	return out
}

// covered reports whether p is one of the busy paths, or above or below one. "" is the storage root, above all.
func covered(p string, busy []string) bool {
	within := func(p, dir string) bool { return dir == "" || p == dir || strings.HasPrefix(p, dir+"/") }
	return slices.ContainsFunc(busy, func(b string) bool { return within(p, b) || within(b, p) })
}

func operationPhase(ctx context.Context, tx *db.Tx, o *operation, phase string) error {
	o.Details.Phase = phase
	b, err := json.Marshal(o.Details)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE file_operations SET details = ? WHERE id = ?`, string(b), o.ID)
	return err
}

func (s *Service) forgetOperation(ctx context.Context, o operation) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM file_operations WHERE id = ?`, o.ID)
	return err
}

func fingerprint(t tree) string {
	h := sha256.New()
	var visit func(tree, string)
	visit = func(n tree, p string) {
		fmt.Fprintf(h, "%q:%t:%d\n", p, n.info.IsDir, n.size)
		sort.Slice(n.kids, func(i, j int) bool { return n.kids[i].info.Name < n.kids[j].info.Name })
		for _, k := range n.kids {
			visit(k, path.Join(p, k.info.Name))
		}
	}
	visit(t, "")
	return hex.EncodeToString(h.Sum(nil))
}

func backendTree(ctx context.Context, be storage.Backend, p string) (tree, error) {
	i, err := be.Stat(ctx, p)
	if err != nil {
		return tree{}, err
	}
	return walk(ctx, be, p, i, nil)
}

func verifyTree(ctx context.Context, be storage.Backend, p, expected string) (tree, error) {
	t, err := backendTree(ctx, be, p)
	if err != nil {
		return tree{}, err
	}
	if fingerprint(t) != expected {
		return tree{}, fmt.Errorf("copied tree does not match source: %w", ErrInvalid)
	}
	return t, nil
}

// relocate keeps IDs while moving a subtree, including a detached internal trash root.
func relocate(ctx context.Context, tx *db.Tx, e *Entry, dstSID int64, dst string, parentID int64) error {
	lo, hi := subtree(e.Path)
	if _, err := tx.Exec(ctx, `UPDATE filecache SET storage_id = ?, path = CAST(? AS TEXT) || substr(path, CAST(? AS INTEGER))
		WHERE storage_id = ? AND path >= ? AND path < ?`,
		dstSID, dst, utf8.RuneCountInString(e.Path)+1, e.StorageID, lo, hi); err != nil {
		return err
	}
	var parent any
	if parentID != 0 {
		parent = parentID
	}
	_, err := tx.Exec(ctx, `UPDATE filecache SET storage_id = ?, path = ?, name = ?, parent_id = ? WHERE id = ?`,
		dstSID, dst, path.Base(dst), parent, e.ID)
	return err
}
