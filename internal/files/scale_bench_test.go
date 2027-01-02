package files

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"kaliumstorage/internal/db"
)

// BenchmarkCachedChildrenScale measures indexed folder listing cost without making scale runs part of the unit suite.
func BenchmarkCachedChildrenScale(b *testing.B) {
	count := 1000
	if raw := os.Getenv("KALIUMSTORAGE_BENCH_FILES"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			b.Fatalf("invalid KALIUMSTORAGE_BENCH_FILES %q", raw)
		}
		count = parsed
	}
	ctx := context.Background()
	root := b.TempDir()
	if raw := os.Getenv("KALIUMSTORAGE_BENCH_ROOT"); raw != "" {
		var err error
		root, err = os.MkdirTemp(raw, "kaliumstorage-scale-")
		if err != nil {
			b.Fatalf("create benchmark root: %v", err)
		}
		b.Cleanup(func() { os.RemoveAll(root) })
	}
	driver, dsn := "sqlite", filepath.Join(root, "bench.db")
	if raw := os.Getenv("KALIUMSTORAGE_BENCH_PG"); raw != "" {
		driver, dsn = "postgres", raw
	}
	d, err := db.Open(driver, dsn)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { d.Close() })
	if err := d.Migrate(ctx); err != nil {
		b.Fatal(err)
	}
	service, err := New(ctx, d, filepath.Join(root, "data"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(service.Close)
	var storageID int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		storageID, err = service.CreateLocal(ctx, tx, "scale-bench")
		return err
	}); err != nil {
		b.Fatal(err)
	}
	dir, err := service.Mkdir(ctx, storageID, "folder")
	if err != nil {
		b.Fatal(err)
	}
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		for i := 0; i < count; i++ {
			name := fmt.Sprintf("file-%07d.txt", i)
			if _, err := tx.Exec(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag, checksum)
				VALUES (?, ?, ?, ?, FALSE, 1, 0, 0, 'bench', '')`, storageID, "folder/"+name, dir.ID, name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	if os.Getenv("KALIUMSTORAGE_BENCH_PARALLEL") == "1" {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				entries, err := service.CachedChildren(ctx, dir)
				if err != nil {
					b.Fatal(err)
				}
				if len(entries) != count {
					b.Fatalf("children = %d, want %d", len(entries), count)
				}
			}
		})
		return
	}
	for i := 0; i < b.N; i++ {
		entries, err := service.CachedChildren(ctx, dir)
		if err != nil {
			b.Fatal(err)
		}
		if len(entries) != count {
			b.Fatalf("children = %d, want %d", len(entries), count)
		}
	}
}
