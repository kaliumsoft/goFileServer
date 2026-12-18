package users

import (
	"strings"
	"testing"
)

// A new account with a deleted account's name must not see the old files.
func TestReusedUsernameGetsNewHome(t *testing.T) {
	s, ctx := testService(t)
	old := mustCreate(t, s, ctx, "anna", false)
	if _, _, err := s.Files.Put(ctx, old.HomeStorageID, "secret.txt", strings.NewReader("old"), 3, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	again := mustCreate(t, s, ctx, "anna", false)
	if again.HomeStorageID == old.HomeStorageID {
		t.Fatal("new account shares the deleted account's storage")
	}
	if _, err := s.Files.Get(ctx, again.HomeStorageID, "secret.txt"); err == nil {
		t.Fatal("new account sees the deleted account's file")
	}
	var root string
	if err := s.DB.QueryRow(ctx, `SELECT json_extract(config, '$.root') FROM storages WHERE id = ?`, again.HomeStorageID).Scan(&root); err != nil || !strings.HasPrefix(root, "home/anna-") {
		t.Fatalf("new home root %q: %v", root, err)
	}
}
