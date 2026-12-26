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
	if len(writes) != 1 || !strings.HasPrefix(writes[0], "/bucket/.ncc/key-check-") {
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

// A source migration keeps a copy of the settings of both storages.
func TestUpdateS3KeysDuringSourceMigration(t *testing.T) {
	f := newFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(`<ListBucketResult><Name>bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`))
	}))
	defer srv.Close()
	f.must(f.s.AddS3Mount(f.ctx, "Cloud", S3Mount{Endpoint: strings.TrimPrefix(srv.URL, "http://"), Bucket: "bucket", Region: "us-east-1",
		PathStyle: true, AccessKey: "OLDACCESSKEY1234", SecretKey: "old-secret-key-abcd"}, "all", "", true, false))
	ms, err := f.s.Mounts(f.ctx)
	f.must(err)
	sid := ms[0].StorageID
	config := func() (raw string) {
		t.Helper()
		f.must(f.d.QueryRow(f.ctx, `SELECT config FROM storages WHERE id = ?`, sid).Scan(&raw))
		return raw
	}
	_, err = f.d.Exec(f.ctx, `INSERT INTO slm_policies (id, revision, priority, action) VALUES (900, 1, 0, 'tier')`)
	f.must(err)
	add := `INSERT INTO slm_source_migrations (id, policy_id, source_storage_id, target_storage_id, policy_revision, source_kind, source_config, replacement_kind, replacement_config, state, created_at, updated_at)
		VALUES (?, 900, ?, ?, 1, 's3', ?, 's3', ?, 'running', 1, 1)`
	_, err = f.d.Exec(f.ctx, add, 1, sid, f.a.HomeStorageID, config(), `{}`)
	f.must(err)
	_, err = f.d.Exec(f.ctx, add, 2, f.a.HomeStorageID, sid, `{}`, `{"Bucket":"bucket","Prefix":"deep","AccessKey":"OLDACCESSKEY1234","SecretKey":"old-secret-key-abcd"}`)
	f.must(err)

	before := config()
	if err := f.s.UpdateS3Keys(f.ctx, ms[0].ID, "NEWACCESSKEY5678", ""); err == nil || !strings.Contains(err.Error(), "migration") || config() != before {
		t.Fatalf("keys changed during a running migration: %v", err)
	}
	_, err = f.d.Exec(f.ctx, `UPDATE slm_source_migrations SET state = 'blocked'`)
	f.must(err)
	f.must(f.s.UpdateS3Keys(f.ctx, ms[0].ID, "NEWACCESSKEY5678", ""))
	var source, replacement string
	f.must(f.d.QueryRow(f.ctx, `SELECT source_config FROM slm_source_migrations WHERE id = 1`).Scan(&source))
	f.must(f.d.QueryRow(f.ctx, `SELECT replacement_config FROM slm_source_migrations WHERE id = 2`).Scan(&replacement))
	if source != config() || source == before { // the switch-over compares them
		t.Fatal("the migration does not know the new source settings")
	}
	if !strings.Contains(replacement, "NEWACCESSKEY5678") || !strings.Contains(replacement, `"Prefix":"deep"`) || strings.Contains(replacement, "OLDACCESSKEY") {
		t.Fatal("the migration would put the old keys back")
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

	// Tiered files, an unfinished drain and an unfinished source migration keep the keys.
	tiered, drained, from, to := add("Tiered"), add("Drained"), add("From"), add("To")
	var copyID, busy int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO slm_policies (revision, enabled, priority, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies, grace_days, trash_days)
		VALUES (1, FALSE, 0, '', '', '[]', 0, 'tier', '{}', 1, 14, 0) RETURNING id`).Scan(&busy))
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state) VALUES (?, ?, 't', '', 'tier', 'verified') RETURNING id`, gen, f.a.HomeStorageID).Scan(&copyID))
	exec(`INSERT INTO slm_tiered (storage_id, path, dir, copy_id, size, mtime) VALUES (?, 'x', '', ?, 1, 1)`, tiered.StorageID, copyID)
	exec(`INSERT INTO slm_tier_drains (policy_id, source_storage_id, target_storage_id, policy_revision, state, created_at, updated_at) VALUES (?, ?, 0, 1, 'blocked', 1, 1)`, busy, drained.StorageID)
	keys := `{"Bucket":"b","AccessKey":"ACCESSKEY1234567","SecretKey":"short"}`
	masked := `{"AccessKey":"******4567","Bucket":"b","SecretKey":"******"}`
	already := `{"SecretKey":"******","AccessKey":"******4567"}` // masked already: must not be written again
	for _, m := range [][3]string{{"blocked", keys, keys}, {"running", keys, keys}, {"done", already, already}} {
		exec(`INSERT INTO slm_source_migrations (policy_id, source_storage_id, target_storage_id, policy_revision, source_kind, source_config, replacement_kind, replacement_config, state, created_at, updated_at)
			VALUES (?, ?, ?, 1, 's3', ?, 's3', ?, ?, 1, 1)`, busy, from.StorageID, to.StorageID, m[1], m[2], m[0])
	}
	configs := func() (out []string) {
		t.Helper()
		rows, err := f.d.Query(f.ctx, `SELECT source_config, replacement_config FROM slm_source_migrations ORDER BY id`)
		f.must(err)
		defer rows.Close()
		for rows.Next() {
			var source, replacement string
			f.must(rows.Scan(&source, &replacement))
			out = append(out, source, replacement)
		}
		f.must(rows.Err())
		return out
	}
	for _, m := range []Mount{tiered, drained, from, to} {
		f.must(f.s.DeleteMount(f.ctx, m.ID))
	}
	prune()
	for _, m := range []Mount{tiered, drained, from, to} {
		check(m.StorageID, false)
	}
	if got := configs(); !slices.Equal(got, []string{keys, keys, keys, keys, already, already}) {
		t.Fatalf("after the first prune: %v", got)
	}
	exec(`DELETE FROM slm_tiered`)
	exec(`UPDATE slm_tier_drains SET state = 'done'`)
	exec(`UPDATE slm_source_migrations SET state = 'done'`)
	prune()
	for _, m := range []Mount{tiered, drained, from, to} {
		check(m.StorageID, true)
	}
	for range 2 { // the second prune leaves a masked row as it is
		if got := configs(); !slices.Equal(got, []string{masked, masked, masked, masked, already, already}) {
			t.Fatalf("finished migrations: %v", got)
		}
		prune()
	}

	// Left behind by an earlier version, with history that must not be retried.
	var left, file int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO storages (kind, config) VALUES ('s3', '{"Bucket":"bucket-left","AccessKey":"a","SecretKey":"b"}') RETURNING id`).Scan(&left))
	prune()
	check(left, true)
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO filecache (storage_id, path, name, is_dir, size, mtime, storage_mtime, etag) VALUES (?, '.ncc/trash/1', '1', FALSE, 1, 1, 1, 'e') RETURNING id`, left).Scan(&file))
	exec(`INSERT INTO trash (owner_id, root_file_id, storage_id, blob_path, original_path, is_dir, size, deleted_at) VALUES (?, ?, ?, '.ncc/trash/1', 'old.txt', FALSE, 1, 1)`, f.a.ID, file, left)
	exec(`INSERT INTO versions (file_id, storage_id, blob_path, size, mtime, created_at) VALUES (?, ?, '.ncc/versions/1', 1, 1, 1)`, file, left)
	exec(`INSERT INTO dropped_versions (storage_id, blob_path, path, dropped_at) VALUES (?, '.ncc/versions/2', 'gone.txt', 1)`, left)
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
}
