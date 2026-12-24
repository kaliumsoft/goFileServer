package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"ncclone/internal/db"
)

const day = 24 * time.Hour

func dropped(t *testing.T, s *Service) (paths, blobs []string) {
	t.Helper()
	rows, err := s.DB.Query(context.Background(), `SELECT path, blob_path FROM dropped_versions ORDER BY path, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p, b string
		if err := rows.Scan(&p, &b); err != nil {
			t.Fatal(err)
		}
		paths, blobs = append(paths, p), append(blobs, b)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return paths, blobs
}

func age(t *testing.T, s *Service, d time.Duration) {
	t.Helper()
	if _, err := s.DB.Exec(context.Background(), `UPDATE dropped_versions SET dropped_at = ?`, time.Now().Add(-d).Unix()); err != nil {
		t.Fatal(err)
	}
}

func prune(t *testing.T, s *Service, versionAge time.Duration) {
	t.Helper()
	if err := s.Prune(context.Background(), versionAge, 0); err != nil {
		t.Fatal(err)
	}
}

func blobExists(t *testing.T, s *Service, blob string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(s.DataDir, "home/test", blob))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// removeOutside removes p from the disk and lists the root, so that the index forgets it.
func removeOutside(t *testing.T, s *Service, sid int64, p string) {
	t.Helper()
	ctx := context.Background()
	if err := os.RemoveAll(filepath.Join(s.DataDir, "home/test", p)); err != nil {
		t.Fatal(err)
	}
	root, err := s.Get(ctx, sid, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Children(ctx, root); err != nil {
		t.Fatal(err)
	}
}

func TestDroppedVersionsArePrunedLater(t *testing.T) {
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "a.raw", "one")
	putText(t, s, sid, "a.raw", "two")
	removeOutside(t, s, sid, "a.raw")
	paths, blobs := dropped(t, s)
	if !slices.Equal(paths, []string{"a.raw"}) || !blobExists(t, s, blobs[0]) {
		t.Fatalf("recorded %v %v", paths, blobs)
	}
	for _, c := range []struct{ old, versionAge time.Duration }{
		{29 * day, time.Nanosecond}, // too young to rescue by hand
		{400 * day, 0},              // versions are kept for good
		{40 * day, 60 * day},        // a longer version age counts
	} {
		age(t, s, c.old)
		prune(t, s, c.versionAge)
		if p, _ := dropped(t, s); len(p) != 1 || !blobExists(t, s, blobs[0]) {
			t.Fatalf("pruned at age %v with version age %v", c.old, c.versionAge)
		}
	}
	age(t, s, 31*day)
	prune(t, s, time.Nanosecond)
	if p, _ := dropped(t, s); len(p) != 0 || blobExists(t, s, blobs[0]) {
		t.Fatalf("still there: %v", p)
	}
}

func TestDroppedVersionsInRemovedFolder(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	if _, err := s.Mkdir(ctx, sid, "d"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"d/a", "d/b"} {
		putText(t, s, sid, p, "one")
		putText(t, s, sid, p, "two")
	}
	removeOutside(t, s, sid, "d")
	paths, blobs := dropped(t, s)
	if !slices.Equal(paths, []string{"d/a", "d/b"}) {
		t.Fatalf("recorded %v", paths)
	}
	// A blob that someone removed by hand is no error.
	if err := os.Remove(filepath.Join(s.DataDir, "home/test", blobs[0])); err != nil {
		t.Fatal(err)
	}
	age(t, s, 31*day)
	prune(t, s, day)
	if p, _ := dropped(t, s); len(p) != 0 || blobExists(t, s, blobs[1]) {
		t.Fatalf("still there: %v", p)
	}
}

func TestDroppedVersionsKeepBlobsInUse(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	putText(t, s, sid, "old", "one")
	putText(t, s, sid, "old", "two")
	putText(t, s, sid, "new", "three")
	src := putText(t, s, sid, "new", "four")
	moved, _, err := s.Move(ctx, src, "old", true)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := dropped(t, s); len(p) != 0 {
		t.Fatalf("moved versions count as dropped: %v", p)
	}
	// Prune must not rely on that: a record of a blob in use only loses the record.
	if _, err := s.DB.Exec(ctx, `INSERT INTO dropped_versions (storage_id, blob_path, path, dropped_at)
		SELECT storage_id, blob_path, 'old', 0 FROM versions`); err != nil {
		t.Fatal(err)
	}
	prune(t, s, 365*day)
	if p, _ := dropped(t, s); len(p) != 0 {
		t.Fatalf("records left: %v", p)
	}
	versions, err := s.Versions(ctx, moved.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range versions {
		f, err := s.Open(ctx, v.StorageID, v.BlobPath)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(b))
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"one", "three", "two"}) {
		t.Fatalf("versions: %q", got)
	}
}

func TestPurgeTrashDropsNoVersions(t *testing.T) {
	ctx := context.Background()
	s, sid, uid := lifecycleService(t)
	putText(t, s, sid, "a", "one")
	e := putText(t, s, sid, "a", "two")
	tomb, err := s.Trash(ctx, e, uid, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeTrash(ctx, *tomb); err != nil {
		t.Fatal(err)
	}
	if p, _ := dropped(t, s); len(p) != 0 {
		t.Fatalf("records left: %v", p)
	}
}

func TestRemoveLeftoverHomeRecordsVersionsElsewhere(t *testing.T) {
	ctx := context.Background()
	s, sid, _ := lifecycleService(t)
	var gone int64
	if err := s.DB.InTx(ctx, func(tx *db.Tx) (err error) {
		gone, err = s.CreateHome(ctx, tx, "gone")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	putText(t, s, sid, "a", "one")
	e := putText(t, s, sid, "a", "two")
	if _, _, err := s.MoveTo(ctx, e, gone, "a", false); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveLeftoverHome(ctx, gone); err != nil {
		t.Fatal(err)
	}
	paths, blobs := dropped(t, s)
	if !slices.Equal(paths, []string{"a"}) || !blobExists(t, s, blobs[0]) {
		t.Fatalf("recorded %v %v", paths, blobs)
	}
	age(t, s, 31*day)
	prune(t, s, day)
	if p, _ := dropped(t, s); len(p) != 0 || blobExists(t, s, blobs[0]) {
		t.Fatalf("still there: %v", p)
	}
}
