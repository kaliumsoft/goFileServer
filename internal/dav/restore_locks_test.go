package dav

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

func lockTarget(t *testing.T, h *Handler, u *users.User, path string) string {
	t.Helper()
	r := httptest.NewRequest("LOCK", path, strings.NewReader(`<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`))
	r = r.WithContext(auth.With(r.Context(), &auth.Identity{User: u}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Header().Get("Lock-Token") == "" {
		t.Fatalf("LOCK: %d %s", w.Code, w.Body.String())
	}
	return "(" + w.Header().Get("Lock-Token") + ")"
}

func TestChunkFinalizeHonorsDestinationLock(t *testing.T) {
	h, u := uploadHandler(t)
	const dst = "/remote.php/dav/files/alice/file.txt"
	const up = "/remote.php/dav/uploads/alice/transfer"
	uploadRequest(t, h, u, "PUT", dst, "old", http.StatusCreated)
	token := lockTarget(t, h, u, dst)
	uploadRequest(t, h, u, "MKCOL", up, "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", up+"/1", "new", http.StatusCreated)
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusLocked, "Destination", dst)
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "old" {
		t.Fatalf("locked destination changed to %q", got)
	}
	if listing := uploadRequest(t, h, u, "PROPFIND", up, "", http.StatusMultiStatus, "Depth", "1"); !strings.Contains(listing, "/transfer/1</d:href>") {
		t.Fatal("denied assembly removed staged chunk")
	}
	uploadRequest(t, h, u, "MOVE", up+"/.file", "", http.StatusNoContent, "Destination", dst, "If", token)
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "new" {
		t.Fatalf("authorized assembly produced %q", got)
	}
}

func TestTrashRestoreHonorsParentLock(t *testing.T) {
	h, u := uploadHandler(t)
	const folder = "/remote.php/dav/files/alice/folder"
	const dst = folder + "/file.txt"
	uploadRequest(t, h, u, "MKCOL", folder, "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", dst, "old", http.StatusCreated)
	uploadRequest(t, h, u, "DELETE", dst, "", http.StatusNoContent)
	items, err := h.FS.TrashItems(context.Background(), u)
	if err != nil || len(items) != 1 {
		t.Fatalf("trash: %+v, %v", items, err)
	}
	const restore = "/remote.php/dav/trashbin/alice/restore/file.txt"
	src := "/remote.php/dav/trashbin/alice/trash/" + trashSegment(items[0])
	token := lockTarget(t, h, u, folder)
	uploadRequest(t, h, u, "MOVE", src, "", http.StatusLocked, "Destination", restore)
	uploadRequest(t, h, u, "GET", dst, "", http.StatusNotFound)
	items, err = h.FS.TrashItems(context.Background(), u)
	if err != nil || len(items) != 1 {
		t.Fatalf("denied restore changed trash: %+v, %v", items, err)
	}
	uploadRequest(t, h, u, "MOVE", src, "", http.StatusCreated, "Destination", restore, "If", token)
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "old" {
		t.Fatalf("authorized trash restore produced %q", got)
	}
}

func TestVersionRestoreHonorsFileLock(t *testing.T) {
	h, u := uploadHandler(t)
	const dst = "/remote.php/dav/files/alice/file.txt"
	uploadRequest(t, h, u, "PUT", dst, "old", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", dst, "new", http.StatusNoContent)
	n, versions, err := h.FS.Versions(context.Background(), u, "file.txt")
	if err != nil || len(versions) != 1 {
		t.Fatalf("versions: %+v, %v", versions, err)
	}
	src := fmt.Sprintf("/remote.php/dav/versions/alice/versions/%d/%d", n.Entry.ID, versions[0].ID)
	const restore = "/remote.php/dav/versions/alice/restore/file.txt"
	token := lockTarget(t, h, u, dst)
	uploadRequest(t, h, u, "MOVE", src, "", http.StatusLocked, "Destination", restore)
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "new" {
		t.Fatalf("denied version restore changed content to %q", got)
	}
	_, after, err := h.FS.Versions(context.Background(), u, "file.txt")
	if err != nil || len(after) != 1 || after[0].ID != versions[0].ID {
		t.Fatalf("denied restore changed versions: %+v, %v", after, err)
	}
	uploadRequest(t, h, u, "MOVE", src, "", http.StatusCreated, "Destination", restore, "If", token)
	if got := uploadRequest(t, h, u, "GET", dst, "", http.StatusOK); got != "old" {
		t.Fatalf("authorized version restore produced %q", got)
	}
}

// A lock stops everyone else's writes, so a user who may only read must not get one, nor keep one after a cut.
func TestLockNeedsWriteAccess(t *testing.T) {
	h, alice := uploadHandler(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	bob, err := h.FS.Users.Create(ctx, "bob", "", "", "", false)
	must(err)
	const hers, his = "/remote.php/dav/files/alice/Photos", "/remote.php/dav/files/bob/Photos"
	uploadRequest(t, h, alice, "MKCOL", hers, "", http.StatusCreated)
	uploadRequest(t, h, alice, "PUT", hers+"/a.txt", "one", http.StatusCreated)
	sh, err := h.FS.CreateShare(ctx, alice, "Photos", "user", "bob", vfs.Read, 0, "")
	must(err)
	for _, p := range []string{his, his + "/a.txt"} {
		uploadRequest(t, h, bob, "LOCK", p, `<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`, http.StatusForbidden)
	}
	uploadRequest(t, h, alice, "PUT", hers+"/a.txt", "two", http.StatusNoContent)

	must(h.FS.UpdateSharePermissions(ctx, alice, sh.ID, vfs.Read|vfs.Update))
	token := lockTarget(t, h, bob, his+"/a.txt")
	uploadRequest(t, h, alice, "PUT", hers+"/a.txt", "three", http.StatusLocked)
	uploadRequest(t, h, bob, "LOCK", his+"/a.txt", "", http.StatusOK, "If", token)
	must(h.FS.UpdateSharePermissions(ctx, alice, sh.ID, vfs.Read))
	uploadRequest(t, h, bob, "LOCK", his+"/a.txt", "", http.StatusForbidden, "If", token)
}
