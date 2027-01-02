package vfs

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestUpdateS3Keys(t *testing.T) {
	f := newFixture(t)
	// A bucket that knows one access key, and can refuse writes or deletes.
	refuse := ""
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !strings.Contains(r.Header.Get("Authorization"), "Credential=NEWACCESSKEY5678/"):
			w.WriteHeader(http.StatusForbidden)
		case r.Method == refuse:
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodHead && slices.Contains(writes, r.URL.Path):
			w.Header().Set("ETag", `"x"`)
			w.Header().Set("Last-Modified", "Sat, 26 Dec 2026 12:00:00 GMT")
			w.Header().Set("Content-Length", "2")
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut:
			writes = append(writes, r.URL.Path)
			w.Header().Set("ETag", `"x"`)
		case r.Method == http.MethodPost: // deletes go in batches
			w.Write([]byte(`<DeleteResult></DeleteResult>`))
		default:
			w.Write([]byte(`<ListBucketResult><Name>bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`))
		}
	}))
	defer srv.Close()
	f.must(f.s.AddS3Mount(f.ctx, "Cloud", S3Mount{Endpoint: strings.TrimPrefix(srv.URL, "http://"), Bucket: "bucket", Region: "us-east-1",
		PathStyle: true, AccessKey: "OLDACCESSKEY1234", SecretKey: "old-secret-key-abcd"}, "all", "", false, false))
	mount := func() Mount {
		t.Helper()
		ms, err := f.s.Mounts(f.ctx)
		f.must(err)
		return ms[0]
	}
	m := mount()
	if m.AccessKey != "******1234" || m.SecretKey != "******abcd" {
		t.Fatalf("masked keys: %q %q", m.AccessKey, m.SecretKey)
	}
	if _, err := f.s.Files.Backend(f.ctx, m.StorageID); err != nil { // an open backend holds the old keys
		t.Fatal(err)
	}
	for _, keys := range [][2]string{{"", " "}, {"WRONGACCESSKEY99", ""}} {
		if err := f.s.UpdateS3Keys(f.ctx, m.ID, keys[0], keys[1]); err == nil {
			t.Fatalf("%q accepted", keys)
		}
	}
	if got := mount(); got != m {
		t.Fatalf("a refused change was saved: %+v", got)
	}
	for method, want := range map[string]string{http.MethodPut: "cannot be written", http.MethodPost: "cannot delete"} {
		refuse = method
		if err := f.s.UpdateS3Keys(f.ctx, m.ID, "NEWACCESSKEY5678", ""); err == nil || !strings.Contains(err.Error(), want) || mount() != m {
			t.Fatalf("%s refused: keys saved (%v)", refuse, err)
		}
	}
	// A read-only mount needs no write access, but a mirror or tier destination does.
	writes, refuse = nil, http.MethodPut
	if err := f.s.UpdateMount(f.ctx, m.ID, "Cloud", "", "all", "", true, true); !errors.Is(err, errReadOnlySLM) {
		t.Fatalf("a read-only mirror or tier destination was accepted: %v", err)
	}
	if err := f.s.AddMount(f.ctx, "Backup", t.TempDir(), "all", "", true, true); !errors.Is(err, errReadOnlySLM) {
		t.Fatalf("a new read-only mirror or tier destination was accepted: %v", err)
	}
	f.must(f.s.UpdateMount(f.ctx, m.ID, "Cloud", "", "all", "", false, true))
	_, err := f.d.Exec(f.ctx, `UPDATE mounts SET read_only = TRUE WHERE id = ?`, m.ID) // from an older version
	f.must(err)
	if err := f.s.UpdateS3Keys(f.ctx, m.ID, "NEWACCESSKEY5678", ""); err == nil {
		t.Fatal("a mirror or tier destination took keys that cannot write")
	}
	f.must(f.s.UpdateMount(f.ctx, m.ID, "Cloud", "", "all", "", true, false))
	f.must(f.s.UpdateS3Keys(f.ctx, m.ID, "NEWACCESSKEY5678", ""))
	if len(writes) != 0 {
		t.Fatalf("a read-only mount was written to: %v", writes)
	}
	refuse = ""
	f.must(f.s.UpdateMount(f.ctx, m.ID, "Cloud", "", "all", "", false, false))
	f.must(f.s.UpdateS3Keys(f.ctx, m.ID, " NEWACCESSKEY5678 ", ""))
	if len(writes) != 1 || !strings.HasPrefix(writes[0], "/bucket/.kaliumstorage/key-check-") {
		t.Fatalf("test objects: %v", writes)
	}
	if got := mount(); got.AccessKey != "******5678" || got.SecretKey != "******abcd" || got.StorageID != m.StorageID || got.Where != m.Where {
		t.Fatalf("after the change: %+v", got)
	}
	be, err := f.s.Files.Backend(f.ctx, m.StorageID)
	f.must(err)
	if _, err := be.List(f.ctx, ""); err != nil {
		t.Fatalf("the open backend still has the old keys: %v", err)
	}

	f.must(f.s.AddMount(f.ctx, "Local", t.TempDir(), "all", "", false, false))
	ms, err := f.s.Mounts(f.ctx)
	f.must(err)
	for _, m := range ms {
		if m.Kind == "local" && f.s.UpdateS3Keys(f.ctx, m.ID, "NEWACCESSKEY5678", "x") == nil {
			t.Fatal("a local mount took S3 keys")
		}
	}
	for in, want := range map[string]string{"": "", "short-key": "******", "123456789012": "******9012"} {
		if got := maskKey(in); got != want {
			t.Errorf("maskKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestForgetS3Keys(t *testing.T) {
	f := newFixture(t)
	add := func(point string) Mount {
		t.Helper()
		f.must(f.s.AddS3Mount(f.ctx, point, S3Mount{Endpoint: "s3.invalid", Bucket: "bucket-" + point, Region: "us-east-1",
			AccessKey: "ACCESSKEY1234567", SecretKey: "secret-key-abcd"}, "all", "", false, false))
		ms, err := f.s.Mounts(f.ctx)
		f.must(err)
		for _, m := range ms {
			if m.Point == point {
				return m
			}
		}
		t.Fatal("no mount " + point)
		return Mount{}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := f.d.Exec(f.ctx, q, args...)
		f.must(err)
	}
	check := func(sid int64, removed bool) {
		t.Helper()
		var kind, cfg string
		f.must(f.d.QueryRow(f.ctx, `SELECT kind, config FROM storages WHERE id = ?`, sid).Scan(&kind, &cfg))
		hasKeys := strings.Contains(cfg, "AccessKey") && strings.Contains(cfg, "SecretKey")
		noKeys := !strings.Contains(cfg, "AccessKey") && !strings.Contains(cfg, "SecretKey")
		if !strings.Contains(cfg, "bucket") || removed && (kind != "removed" || !noKeys) || !removed && (kind != "s3" || !hasKeys) {
			t.Fatalf("storage %d, removed %v: kind %q, keys kept %v", sid, removed, kind, hasKeys)
		}
	}
	prune := func() {
		t.Helper()
		f.must(f.s.Prune(f.ctx, time.Hour, time.Hour))
	}

	kept, plain := add("Kept"), add("Plain")
	if _, err := f.s.Files.Backend(f.ctx, plain.StorageID); err != nil {
		t.Fatal(err)
	}
	f.must(f.s.DeleteMount(f.ctx, plain.ID))
	check(plain.StorageID, true)
	check(kept.StorageID, false)
	if _, err := f.s.Files.Backend(f.ctx, plain.StorageID); err == nil {
		t.Fatal("the backend with the old keys is still cached")
	}

	// A mirror destination and a mirror copy keep the keys until nothing refers to them.
	dest, copied := add("Destination"), add("Copied")
	var policy, gen int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO slm_policies (revision, enabled, priority, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies, grace_days, trash_days)
		VALUES (1, FALSE, 0, '', '', '[]', 0, 'mirror', '{}', 1, 14, 0) RETURNING id`).Scan(&policy))
	exec(`INSERT INTO slm_policy_destinations (policy_id, storage_id, prefix, priority, role) VALUES (?, ?, '', 1, 'required')`, policy, dest.StorageID)
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO slm_generations (size, sha256, created_at, state) VALUES (1, '', 1, 'ready') RETURNING id`).Scan(&gen))
	exec(`INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state) VALUES (?, ?, 'a', '', 'replica', 'verified')`, gen, copied.StorageID)
	f.must(f.s.DeleteMount(f.ctx, dest.ID))
	f.must(f.s.DeleteMount(f.ctx, copied.ID))
	prune()
	check(dest.StorageID, false)
	check(copied.StorageID, false)
	exec(`DELETE FROM slm_policies WHERE id = ?`, policy)
	exec(`DELETE FROM slm_copies WHERE storage_id = ?`, copied.StorageID)
	prune()
	check(dest.StorageID, true)
	check(copied.StorageID, true)

	// An open multipart upload of an ended job keeps the keys, to abort it.
	uploading := add("Uploading")
	var job int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run)
		VALUES ('u', ?, 'copy', ?, 1, 'failed', 0) RETURNING id`, gen, uploading.StorageID).Scan(&job))
	exec(`INSERT INTO slm_job_uploads (job_id, upload_id, part_size, created_at) VALUES (?, 'up', 1, 1)`, job)
	f.must(f.s.DeleteMount(f.ctx, uploading.ID))
	prune()
	check(uploading.StorageID, false)
	exec(`DELETE FROM slm_job_uploads`)
	prune()
	check(uploading.StorageID, true)

	// Left behind by an earlier version, with history that must not be retried.
	var left, file int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO storages (kind, config) VALUES ('s3', '{"Bucket":"bucket-left","AccessKey":"a","SecretKey":"b"}') RETURNING id`).Scan(&left))
	prune()
	check(left, true)
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO filecache (storage_id, path, name, is_dir, size, mtime, storage_mtime, etag) VALUES (?, '.kaliumstorage/trash/1', '1', FALSE, 1, 1, 1, 'e') RETURNING id`, left).Scan(&file))
	exec(`INSERT INTO trash (owner_id, root_file_id, storage_id, blob_path, original_path, is_dir, size, deleted_at) VALUES (?, ?, ?, '.kaliumstorage/trash/1', 'old.txt', FALSE, 1, 1)`, f.a.ID, file, left)
	exec(`INSERT INTO versions (file_id, storage_id, blob_path, size, mtime, created_at) VALUES (?, ?, '.kaliumstorage/versions/1', 1, 1, 1)`, file, left)
	prune() // the expired trash and version are skipped, not failed
	if items, err := f.s.TrashItems(f.ctx, f.a); err != nil || len(items) != 0 {
		t.Fatalf("trash of a removed storage is listed: %v %v", items, err)
	}
	f.must(f.s.Files.Prune(f.ctx, time.Hour, time.Hour))

	f.must(f.s.UpdateMount(f.ctx, kept.ID, "Kept", "other", "all", "", false, false))
	ms, err := f.s.Mounts(f.ctx)
	f.must(err)
	check(kept.StorageID, true)
	check(ms[0].StorageID, false)
	f.must(f.s.DeleteMount(f.ctx, ms[0].ID))
	f.must(f.s.Scan(f.ctx))
}
