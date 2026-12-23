package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path"
	"slices"
	"strings"

	"ncclone/internal/db"
)

// ScanStats counts what Scan did.
type ScanStats struct {
	Files, Recorded, Mismatched, Failed int
}

type scanProgressKey struct{}

// WithScanProgress calls fn before each file read with its path and one-based index.
func WithScanProgress(ctx context.Context, fn func(string, int)) context.Context {
	return context.WithValue(ctx, scanProgressKey{}, fn)
}

// Scan picks up outside changes at p on one storage ("" = all of it), reads every file there and records its SHA-256.
// A file that no longer matches its recorded hash is reported and keeps that hash. A failing file or folder is reported and skipped.
func (s *Service) Scan(ctx context.Context, sid int64, p string, report func(p, problem string)) (ScanStats, error) {
	var st ScanStats
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p != "" { // the parent's listing tells whether p itself was added, changed or removed
		parent, err := s.Get(ctx, sid, parentOf(p))
		if err != nil {
			return st, err
		}
		if err := s.reconcile(ctx, parent); err != nil {
			return st, err
		}
	}
	root, err := s.Get(ctx, sid, p)
	if err != nil {
		return st, err
	}
	var walk func(*Entry) error
	walk = func(dir *Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.reconcile(ctx, dir); err != nil {
			st.Failed++
			report(dir.Path, err.Error())
			return nil
		}
		kids, err := s.CachedChildren(ctx, dir)
		if err != nil {
			return err
		}
		var found []*Entry
		for _, e := range kids {
			switch {
			case internal(path.Clean(e.Path)):
			case e.IsDir:
				if err := walk(e); err != nil {
					return err
				}
			default:
				found = append(found, e)
			}
		}
		for batch := range slices.Chunk(found, scanBatch) {
			if err := s.scanFiles(ctx, batch, &st, report); err != nil {
				return err
			}
		}
		return nil
	}
	if !root.IsDir {
		return st, s.scanFiles(ctx, []*Entry{root}, &st, report)
	}
	return st, walk(root)
}

// scanBatch is how many files share one hash lookup and one commit.
const scanBatch = 500

// scanFiles returns only database errors: a file that cannot be read is counted and reported.
func (s *Service) scanFiles(ctx context.Context, batch []*Entry, st *ScanStats, report func(p, problem string)) error {
	sums := map[int64]string{}
	progress, _ := ctx.Value(scanProgressKey{}).(func(string, int))
	var args []any
	for _, e := range batch {
		if err := ctx.Err(); err != nil {
			return err
		}
		st.Files++
		if progress != nil {
			progress(e.Path, st.Files)
		}
		sum, err := s.readHash(ctx, e)
		if err != nil {
			st.Failed++
			report(e.Path, err.Error())
			continue
		}
		sums[e.ID] = sum
		args = append(args, e.ID)
	}
	if len(args) == 0 {
		return nil
	}
	// Read after hashing: a file changed or removed meanwhile has another ETag or no row, and is left alone.
	type row struct{ etag, sha256 string }
	recorded := map[int64]row{}
	rows, err := s.DB.Query(ctx, `SELECT id, etag, sha256 FROM filecache WHERE id IN (?`+strings.Repeat(",?", len(args)-1)+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r row
		if err := rows.Scan(&id, &r.etag, &r.sha256); err != nil {
			return err
		}
		recorded[id] = r
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var missing []*Entry
	for _, e := range batch {
		sum, read := sums[e.ID]
		r, ok := recorded[e.ID]
		switch {
		case !read || !ok || r.etag != e.ETag:
		case r.sha256 == "":
			missing = append(missing, e)
		case r.sha256 != sum:
			st.Mismatched++
			report(e.Path, "sha256 mismatch: recorded "+r.sha256+", read "+sum)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if err := s.DB.InTx(ctx, func(tx *db.Tx) error {
		for _, e := range missing {
			if _, err := tx.Exec(ctx, `UPDATE filecache SET sha256 = ? WHERE id = ? AND etag = ?`, sums[e.ID], e.ID, e.ETag); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	st.Recorded += len(missing)
	return nil
}

func (s *Service) readHash(ctx context.Context, e *Entry) (string, error) {
	be, err := s.Backend(ctx, e.StorageID)
	if err != nil {
		return "", err
	}
	f, err := be.Open(ctx, e.Path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
