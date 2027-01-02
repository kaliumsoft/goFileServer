package dav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kaliumstorage/internal/users"
)

func sha256Sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return "SHA256:" + hex.EncodeToString(h[:])
}

// wantChecksums checks the whole oc:checksums element of one file; "" wants the empty one.
func wantChecksums(t *testing.T, h *Handler, u *users.User, path, sum string) {
	t.Helper()
	want := "<oc:checksums/>"
	if sum != "" {
		want = "<oc:checksums><oc:checksum>" + sum + "</oc:checksum></oc:checksums>"
	}
	got := uploadRequest(t, h, u, "PROPFIND", path, "", http.StatusMultiStatus, "Depth", "0")
	if !strings.Contains(got, want) {
		t.Fatalf("PROPFIND %s: want %s in %s", path, want, got)
	}
}

func TestPropfindListsSHA256WithoutUploadedChecksum(t *testing.T) {
	h, u := uploadHandler(t)
	const dst = "/remote.php/dav/files/alice/file.txt"
	uploadRequest(t, h, u, "PUT", dst, "hello world", http.StatusCreated)
	wantChecksums(t, h, u, dst, sha256Sum("hello world"))
}

func TestPropfindKeepsUploadedChecksum(t *testing.T) {
	h, u := uploadHandler(t)
	const dst = "/remote.php/dav/files/alice/file.txt"
	const sha1 = "SHA1:2aae6c35c94fcfb415dbe95f408b9ce91ee846ed"
	uploadRequest(t, h, u, "PUT", dst, "hello world", http.StatusCreated, "OC-Checksum", sha1)
	wantChecksums(t, h, u, dst, sha1)
}

func TestPropfindDropsStaleHashAfterDiskChange(t *testing.T) {
	h, u := uploadHandler(t)
	const dir = "/remote.php/dav/files/alice/"
	uploadRequest(t, h, u, "PUT", dir+"plain.txt", "hello world", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", dir+"sent.txt", "hello world", http.StatusCreated,
		"OC-Checksum", "SHA1:2aae6c35c94fcfb415dbe95f408b9ce91ee846ed")
	for _, name := range []string{"plain.txt", "sent.txt"} {
		if err := os.WriteFile(filepath.Join(h.Files.DataDir, "home", "alice", name), []byte("changed on disk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Files.Rescan(context.Background(), u.HomeStorageID); err != nil {
		t.Fatal(err)
	}
	wantChecksums(t, h, u, dir+"plain.txt", sha256Sum("changed on disk"))
	wantChecksums(t, h, u, dir+"sent.txt", sha256Sum("changed on disk"))
}

func TestPropfindWithoutAnyHashListsNoChecksum(t *testing.T) {
	h, u := uploadHandler(t)
	if err := os.WriteFile(filepath.Join(h.Files.DataDir, "home", "alice", "dropped.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantChecksums(t, h, u, "/remote.php/dav/files/alice/dropped.txt", "")
}
