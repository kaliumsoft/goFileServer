package slm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"context"
	"kaliumstorage/internal/db"
)

type GenerationRecord struct {
	ID, Size, CreatedAt, ManifestRevision int64
	SHA256, State                         string
	SourceStorageID                       int64
	SourcePath                            string
}

type CopyRecord struct {
	ID, GenerationID, StorageID, VerifiedAt, RetireAfter int64
	ObjectKey, ObjectVersion, Role, State, Method        string
}

type EventRecord struct {
	ID, GenerationID, Revision, PublishedAt int64
	Payload                                 string
}

type Snapshot struct {
	Version     int                `json:"version"`
	GeneratedAt int64              `json:"generated_at"`
	Generations []GenerationRecord `json:"generations"`
	Copies      []CopyRecord       `json:"copies"`
	Events      []EventRecord      `json:"events"`
}

type envelope struct {
	Snapshot Snapshot `json:"snapshot"`
	SHA256   string   `json:"sha256"`
}

// RestoreSnapshot rebuilds SLM metadata in an empty, staged database. Storage credentials and user data stay out
// of manifests; recovered storage rows are placeholders until an operator supplies their configurations.
func RestoreSnapshot(ctx context.Context, d *db.DB, s Snapshot) error {
	return d.InTx(ctx, func(tx *db.Tx) error {
		storages := map[int64]bool{}
		for _, g := range s.Generations {
			if g.SourceStorageID != 0 {
				storages[g.SourceStorageID] = true
			}
		}
		for _, c := range s.Copies {
			storages[c.StorageID] = true
		}
		for id := range storages {
			if _, err := tx.Exec(ctx, `INSERT INTO storages (id, kind, config) VALUES (?, 'recovered', '{}') ON CONFLICT (id) DO NOTHING`, id); err != nil {
				return err
			}
		}
		for _, g := range s.Generations {
			var source any
			if g.SourceStorageID != 0 {
				source = g.SourceStorageID
			}
			if _, err := tx.Exec(ctx, `INSERT INTO slm_generations (id, size, sha256, created_at, state, manifest_revision, source_storage_id, source_path)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`, g.ID, g.Size, g.SHA256, g.CreatedAt, g.State, g.ManifestRevision, source, g.SourcePath); err != nil {
				return err
			}
		}
		for _, c := range s.Copies {
			if _, err := tx.Exec(ctx, `INSERT INTO slm_copies (id, generation_id, storage_id, object_key, object_version, role, state, verified_at, method, retire_after)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`, c.ID, c.GenerationID, c.StorageID, c.ObjectKey, c.ObjectVersion, c.Role, c.State, c.VerifiedAt, c.Method, c.RetireAfter); err != nil {
				return err
			}
		}
		for _, e := range s.Events {
			if _, err := tx.Exec(ctx, `INSERT INTO slm_manifest_events (id, generation_id, revision, payload, published_at)
				VALUES (?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`, e.ID, e.GenerationID, e.Revision, e.Payload, e.PublishedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

func BuildSnapshot(ctx context.Context, d *db.DB) (Snapshot, error) {
	s := Snapshot{Version: 1, GeneratedAt: time.Now().Unix(), Generations: []GenerationRecord{}, Copies: []CopyRecord{}, Events: []EventRecord{}}
	rows, err := d.Query(ctx, `SELECT id, size, sha256, created_at, state, manifest_revision,
		COALESCE(source_storage_id, 0), source_path FROM slm_generations ORDER BY id`)
	if err != nil {
		return Snapshot{}, err
	}
	for rows.Next() {
		var r GenerationRecord
		if err := rows.Scan(&r.ID, &r.Size, &r.SHA256, &r.CreatedAt, &r.State, &r.ManifestRevision, &r.SourceStorageID, &r.SourcePath); err != nil {
			rows.Close()
			return Snapshot{}, err
		}
		s.Generations = append(s.Generations, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Snapshot{}, err
	}
	rows.Close()
	rows, err = d.Query(ctx, `SELECT id, generation_id, storage_id, object_key, object_version, role, state,
		COALESCE(verified_at, 0), method, COALESCE(retire_after, 0) FROM slm_copies ORDER BY id`)
	if err != nil {
		return Snapshot{}, err
	}
	for rows.Next() {
		var r CopyRecord
		if err := rows.Scan(&r.ID, &r.GenerationID, &r.StorageID, &r.ObjectKey, &r.ObjectVersion, &r.Role, &r.State, &r.VerifiedAt, &r.Method, &r.RetireAfter); err != nil {
			rows.Close()
			return Snapshot{}, err
		}
		s.Copies = append(s.Copies, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Snapshot{}, err
	}
	rows.Close()
	rows, err = d.Query(ctx, `SELECT id, generation_id, revision, payload, published_at FROM slm_manifest_events ORDER BY id`)
	if err != nil {
		return Snapshot{}, err
	}
	for rows.Next() {
		var r EventRecord
		if err := rows.Scan(&r.ID, &r.GenerationID, &r.Revision, &r.Payload, &r.PublishedAt); err != nil {
			rows.Close()
			return Snapshot{}, err
		}
		s.Events = append(s.Events, r)
	}
	return s, rows.Err()
}

func WriteSnapshot(ctx context.Context, d *db.DB, filename string) error {
	s, err := BuildSnapshot(ctx, d)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(s)
	if err != nil {
		return err
	}
	h := sha256.Sum256(payload)
	b, err := json.Marshal(envelope{Snapshot: s, SHA256: hex.EncodeToString(h[:])})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(filename), 0o750); err != nil {
		return err
	}
	tmp := filename + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filename); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func ReadSnapshot(filename string) (Snapshot, error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return Snapshot{}, err
	}
	var e envelope
	if err := json.Unmarshal(b, &e); err != nil {
		return Snapshot{}, err
	}
	payload, err := json.Marshal(e.Snapshot)
	if err != nil {
		return Snapshot{}, err
	}
	h := sha256.Sum256(payload)
	if e.SHA256 != hex.EncodeToString(h[:]) {
		return Snapshot{}, errors.New("SLM recovery manifest checksum mismatch")
	}
	if e.Snapshot.Version != 1 {
		return Snapshot{}, fmt.Errorf("unsupported SLM recovery manifest version %d", e.Snapshot.Version)
	}
	return e.Snapshot, nil
}
