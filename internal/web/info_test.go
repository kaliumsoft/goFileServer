package web

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"ncclone/internal/slm"
	"ncclone/internal/vfs"
)

func TestPageNumbers(t *testing.T) {
	for _, c := range []struct {
		page, pages int
		want        []int
	}{
		{1, 2, []int{1, 2}},
		{1, 25, []int{1, 2, 3, 0, 23, 24, 25}},
		{12, 25, []int{1, 2, 3, 0, 11, 12, 13, 0, 23, 24, 25}},
		{5, 9, []int{1, 2, 3, 4, 5, 6, 7, 8, 9}},
	} {
		if got := pageNumbers(c.page, c.pages); !reflect.DeepEqual(got, c.want) {
			t.Errorf("pageNumbers(%d, %d) = %v, want %v", c.page, c.pages, got, c.want)
		}
	}
}

func TestItemInfo(t *testing.T) {
	e := browserServer(t, "")
	if _, _, err := e.web.FS.Put(t.Context(), e.user, "a.txt", strings.NewReader("data"), 4, 0, "", vfsNoCond); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/info?path=a.txt", nil, false); w.Code != http.StatusForbidden {
		t.Fatalf("without a session: %d", w.Code)
	}
	if w := e.request("GET", "/info?path=missing", nil, true); w.Code != http.StatusNotFound {
		t.Fatalf("missing item: %d", w.Code)
	}
	got := itemInfoRows(t, e, "a.txt")
	if got["Size"] != "4 B (4 bytes)" || got["Type"] != "File" || got["Shared by you"] != "not shared" ||
		got["Mirrors"] != "No verified copies" || got["Current tier"] != "Source" {
		t.Fatalf("info: %v", got)
	}
	if _, err := e.web.FS.Mkdir(t.Context(), e.user, "folder"); err != nil {
		t.Fatal(err)
	}
	folder := itemInfoRows(t, e, "folder")
	if folder["Items"] != "0 indexed" || folder["Mirrors"] != "" || folder["Current tier"] != "" || folder["Next move"] != "" {
		t.Fatalf("folder info: %v", folder)
	}
}

func itemInfoRows(t *testing.T, e *browserEnv, path string) map[string]string {
	t.Helper()
	w := e.request("GET", "/info?path="+path, nil, true)
	var rows [][2]string
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rows) != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	got := map[string]string{}
	for _, row := range rows {
		got[row[0]] = row[1]
	}
	return got
}

func TestSharedFileInfoStorage(t *testing.T) {
	e := browserServer(t, "")
	ctx, db := t.Context(), e.files.DB
	bob, err := e.users.Create(ctx, "bob", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.web.FS.Mkdir(ctx, bob, "private"); err != nil {
		t.Fatal(err)
	}
	const path = "private/note.txt"
	n, _, err := e.web.FS.Put(ctx, bob, path, strings.NewReader("data"), 4, 0, "", vfsNoCond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.web.FS.CreateShare(ctx, bob, path, "user", "alice", vfs.Read, 0, ""); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO storages(id,kind,config,slm_only) VALUES
		(91,'local','{"root":"/srv/secret"}',TRUE),(92,'local','{}',TRUE),(93,'local','{}',TRUE)`)
	exec(`INSERT INTO mounts(storage_id,mount_point,user_id) VALUES (91,'ColdDisk',?),(92,'DeepDisk',?),(93,'BackupDisk',?)`, bob.ID, bob.ID, bob.ID)
	p, err := slm.SavePolicy(ctx, db, slm.Policy{Action: "tier", StorageID: bob.HomeStorageID, MinimumCopies: 1,
		Destinations: []slm.Destination{{StorageID: 91, Priority: 1, IdleDays: 1}, {StorageID: 92, Priority: 2, IdleDays: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	exec(`UPDATE slm_policies SET enabled=TRUE,approved_revision=revision,tier_since=? WHERE id=?`, now, p.ID)
	exec(`INSERT INTO slm_generations(id,size,sha256,created_at,state,source_storage_id,source_path,source_etag)
		SELECT 900,size,sha256,1,'ready',storage_id,path,etag FROM filecache WHERE id=?`, n.Entry.ID)
	exec(`INSERT INTO slm_copies(id,generation_id,storage_id,object_key,object_version,role,state) VALUES
		(901,900,91,'secret-key/tier','','tier','verified'),(902,900,93,'secret-key/backup','','replica','verified')`)
	exec(`INSERT INTO slm_tiered(storage_id,path,dir,copy_id,size,mtime,released,entered_at)
		SELECT storage_id,path,'private',901,size,storage_mtime,TRUE,? FROM filecache WHERE id=?`, now, n.Entry.ID)
	exec(`INSERT INTO slm_access_buckets(file_id,day,reads,last_at) VALUES (?,'2020-01-01',3,1577836800)`, n.Entry.ID)
	e.files.Observe = true
	got := itemInfoRows(t, e, "note.txt")
	if got["You can"] != "read" || got["Mirrors"] != "1 verified copy" || got["Current tier"] != "Tier 1" ||
		!strings.Contains(got["Next move"], "tier 2") || !strings.Contains(got["Next move"], "if unread") {
		t.Fatalf("shared info: %v", got)
	}
	for k, v := range got {
		for _, secret := range []string{"ColdDisk", "DeepDisk", "BackupDisk", "/srv/secret", "secret-key", "private/"} {
			if strings.Contains(k+v, secret) {
				t.Errorf("shared info exposes %q in %s", secret, k)
			}
		}
	}
	exec(`UPDATE users SET is_admin=TRUE WHERE id=?`, e.user.ID)
	admin := itemInfoRows(t, e, "note.txt")
	if !strings.Contains(admin["Mirrors"], "BackupDisk") || !strings.Contains(admin["Current tier"], "ColdDisk") ||
		!strings.Contains(admin["Next move"], "DeepDisk") {
		t.Errorf("admin info: %v", admin)
	}
	var reads, last int64
	if err := db.QueryRow(ctx, `SELECT SUM(reads),MAX(last_at) FROM slm_access_buckets WHERE file_id=?`, n.Entry.ID).Scan(&reads, &last); err != nil || reads != 3 || last != 1577836800 {
		t.Fatalf("after opening info: reads=%d last=%d err=%v", reads, last, err)
	}
}
