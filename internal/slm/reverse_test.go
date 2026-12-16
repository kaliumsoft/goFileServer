package slm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

func TestBuildReversePlanRequiresVerifiedCopies(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}'), ('local', '{}')`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (1, '', 1, 'ready', 1, 'a.txt') RETURNING id`).Scan(&generation)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildReversePlan(ctx, d, 2); err == nil {
		t.Fatal("planned reverse migration without verified copy")
	}
	if _, err := d.Exec(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
		VALUES (?, 2, 'object', '', 'replica', 'verified', 1, 'test')`, generation); err != nil {
		t.Fatal(err)
	}
	items, err := BuildReversePlan(ctx, d, 2)
	if err != nil || len(items) != 1 || items[0].ObjectKey != "object" {
		t.Fatalf("reverse plan = %+v, err = %v", items, err)
	}
	if err := CommitReverseCutover(ctx, d, items, 2); err != nil {
		t.Fatal(err)
	}
	var sourceID int64
	if err := d.QueryRow(ctx, `SELECT source_storage_id FROM slm_generations WHERE id = ?`, generation).Scan(&sourceID); err != nil || sourceID != 2 {
		t.Fatalf("cutover source = %d, err = %v", sourceID, err)
	}
}

func TestExecuteReversePlanVerifiesMaterializedBytes(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	var replica, target int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		replica, err = fs.CreateLocal(ctx, tx, "replica")
		if err != nil {
			return err
		}
		target, err = fs.CreateLocal(ctx, tx, "target")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	be, err := fs.Backend(ctx, replica)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.Write(ctx, "object", strings.NewReader("round trip"), 10, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := ExecuteReversePlan(ctx, fs, []ReverseItem{{GenerationID: 1, ReplicaID: replica, ObjectKey: "object", SourcePath: "restored.txt", Size: 10}}, target); err != nil {
		t.Fatal(err)
	}
	if err := VerifyReverseCutover(ctx, fs, []ReverseItem{{GenerationID: 1, SourcePath: "restored.txt", Size: 10}}, target); err != nil {
		t.Fatal(err)
	}
	if err := be.Remove(ctx, "object"); err != nil {
		t.Fatal(err)
	}
	if err := fs.InvalidateBackend(replica); err != nil {
		t.Fatal(err)
	}
	f, err := fs.Open(ctx, target, "restored.txt")
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(content) != "round trip" {
		t.Fatalf("restored = %q, err = %v", content, err)
	}
}

func TestMixedTierReverseCutoverDetachesOldSources(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	var sourceA, sourceB, replicaA, replicaB, target int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		for _, root := range []string{"source-a", "source-b", "replica-a", "replica-b", "target"} {
			id, createErr := fs.CreateLocal(ctx, tx, root)
			if createErr != nil {
				return createErr
			}
			switch root {
			case "source-a":
				sourceA = id
			case "source-b":
				sourceB = id
			case "replica-a":
				replicaA = id
			case "replica-b":
				replicaB = id
			case "target":
				target = id
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		storage int64
		path    string
		data    string
	}{
		{sourceA, "a.txt", "alpha"},
		{sourceB, "b.txt", "bravo"},
	} {
		if _, _, err := fs.Put(ctx, item.storage, item.path, strings.NewReader(item.data), int64(len(item.data)), 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct {
		storage int64
		key     string
		data    string
	}{
		{replicaA, "a-object", "alpha"},
		{replicaB, "b-object", "bravo"},
	} {
		be, err := fs.Backend(ctx, item.storage)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := be.Write(ctx, item.key, strings.NewReader(item.data), int64(len(item.data)), time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	alphaHash := sha256.Sum256([]byte("alpha"))
	bravoHash := sha256.Sum256([]byte("bravo"))
	var generations []int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		for _, item := range []struct {
			source, replica int64
			path, key, hash string
			data            string
		}{
			{sourceA, replicaA, "a.txt", "a-object", hex.EncodeToString(alphaHash[:]), "alpha"},
			{sourceB, replicaB, "b.txt", "b-object", hex.EncodeToString(bravoHash[:]), "bravo"},
		} {
			var generation int64
			if err := tx.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path)
				VALUES (?, ?, 1, 'ready', ?, ?) RETURNING id`, len(item.data), item.hash, item.source, item.path).Scan(&generation); err != nil {
				return err
			}
			generations = append(generations, generation)
			if _, err := tx.Exec(ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
				VALUES (?, ?, ?, '', 'replica', 'verified', 1, 'test')`, generation, item.replica, item.key); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	items, err := BuildReversePlan(ctx, d, target)
	if err != nil || len(items) != len(generations) {
		t.Fatalf("reverse plan = %+v, err = %v", items, err)
	}
	if err := ExecuteReversePlan(ctx, fs, items, target); err != nil {
		t.Fatal(err)
	}
	if err := CommitReverseCutover(ctx, d, items, target); err != nil {
		t.Fatal(err)
	}
	if err := VerifyReverseCutover(ctx, fs, items, target); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		storage int64
		path    string
	}{
		{sourceA, "a.txt"},
		{sourceB, "b.txt"},
	} {
		be, err := fs.Backend(ctx, item.storage)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.Remove(ctx, item.path); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct {
		path, want string
	}{
		{"a.txt", "alpha"},
		{"b.txt", "bravo"},
	} {
		f, err := fs.Open(ctx, target, item.path)
		if err != nil {
			t.Fatal(err)
		}
		got, readErr := io.ReadAll(f)
		f.Close()
		if readErr != nil || string(got) != item.want {
			t.Fatalf("target %s = %q, err=%v", item.path, got, readErr)
		}
	}
}

func TestExecuteReversePlanLiveS3(t *testing.T) {
	config := os.Getenv("NCCLONE_TEST_S3")
	if config == "" {
		t.Skip("NCCLONE_TEST_S3 not set")
	}
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	var replica, target int64
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		var err error
		target, err = fs.CreateLocal(ctx, tx, "target")
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('s3', ?) RETURNING id`, config).Scan(&replica)
	}); err != nil {
		t.Fatal(err)
	}
	remote, err := fs.Backend(ctx, replica)
	if err != nil {
		t.Fatal(err)
	}
	key := "slm-round-trip-" + t.Name()
	defer remote.Remove(ctx, key)
	if _, err := remote.Write(ctx, key, strings.NewReader("live round trip"), 15, time.Time{}); err != nil {
		t.Fatal(err)
	}
	item := ReverseItem{GenerationID: 1, ReplicaID: replica, ObjectKey: key, SourcePath: "live.txt", Size: 15}
	if err := ExecuteReversePlan(ctx, fs, []ReverseItem{item}, target); err != nil {
		t.Fatal(err)
	}
	if err := VerifyReverseCutover(ctx, fs, []ReverseItem{item}, target); err != nil {
		t.Fatal(err)
	}
}
