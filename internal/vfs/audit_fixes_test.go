package vfs

import (
	"strings"
	"testing"
)

func TestReservedNameMatchesCaseInsensitiveFileSystems(t *testing.T) {
	for _, p := range []string{".ncc", ".NCC", ".Ncc.", ".ncc ", "x/.NCC", ".ncc/tmp", "x/.ncc./y"} {
		if validPath(p) {
			t.Errorf("validPath(%q) = true, want false", p)
		}
	}
	for _, p := range []string{".NCC/a", ".ncc.", ".ncc/x"} {
		if !hidden(p) {
			t.Errorf("hidden(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"ncc", ".nccx", "a/.ncc", ".ncc2"} {
		if hidden(p) {
			t.Errorf("hidden(%q) = true, want false", p)
		}
	}
	if !validPath("ncc/.nccx") {
		t.Error("ordinary names rejected")
	}
}

// Link tokens are stored as hashes, the clear token is returned once, and old clear tokens are converted.
func TestLinkTokenStoredAsHash(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "link", "", Read, 0, "")
	f.must(err)
	var stored string
	f.must(f.d.QueryRow(f.ctx, `SELECT token FROM shares WHERE id = ?`, sh.ID).Scan(&stored))
	if stored == sh.Token || stored != HashToken(sh.Token) {
		t.Fatalf("token stored in clear: %q", stored)
	}
	if got, err := f.s.LinkPublic(f.ctx, sh.Token); err != nil || got.ID != sh.ID {
		t.Fatalf("clear token no longer resolves: %v", err)
	}
	if listed, _ := f.s.MyShares(f.ctx, f.a); len(listed) != 1 || listed[0].Token != "" {
		t.Fatalf("share list exposes a token: %+v", listed)
	}
	legacy := strings.Repeat("ab", 24) // 48 hex characters: a token stored before hashing
	_, err = f.d.Exec(f.ctx, `UPDATE shares SET token = ? WHERE id = ?`, legacy, sh.ID)
	f.must(err)
	f.must(f.s.HashLegacyLinkTokens(f.ctx))
	if _, err := f.s.LinkPublic(f.ctx, legacy); err != nil {
		t.Fatalf("legacy link stopped working after conversion: %v", err)
	}
}

// A link is served only while its owner can still read the item.
func TestOwnerReachesOnlyItsOwnStorageOrGrantedRoots(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "link", "", Read, 0, "")
	f.must(err)
	if !f.s.ownerReaches(f.ctx, sh) {
		t.Fatal("owner cannot reach its own file")
	}
	other := *sh
	other.StorageID = f.b.HomeStorageID
	if f.s.ownerReaches(f.ctx, &other) {
		t.Fatal("owner reaches a storage it has no grant on")
	}
}
