package slm

import (
	"fmt"
	"io"
	"testing"
)

func TestFlatKeyOnlyMatchesLegacyLayout(t *testing.T) {
	if !flatKey("bk/slm-tier-42-a.txt", "bk", 42) {
		t.Fatal("legacy prefixed tier key not recognized")
	}
	for _, key := range []string{"storage-1/slm-tier-42-a.txt", "bk/storage-1/slm-tier-42-a.txt"} {
		if flatKey(key, "", 42) || flatKey(key, "bk", 42) {
			t.Fatalf("tree key %q classified as legacy flat key", key)
		}
	}
}

func TestMirrorKeepsSourceTreeAndOldVersions(t *testing.T) {
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "one", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: "bk"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "second", 20)
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	b, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	var first int64
	if err := f.d.QueryRow(f.ctx, "SELECT MIN(id) FROM slm_generations").Scan(&first); err != nil {
		t.Fatal(err)
	}
	label := fmt.Sprintf("storage-%d", f.source)
	for key, want := range map[string]string{
		"bk/" + label + "/docs/a.txt":                              "second",
		fmt.Sprintf("bk/.versions/%s/docs/a.txt.%d", label, first): "one",
	} {
		r, err := b.Open(f.ctx, key)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		got, _ := io.ReadAll(r)
		r.Close()
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
		var n int
		if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_copies WHERE storage_id=? AND object_key=? AND state='verified'", f.destA, key).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: %d verified rows %v", key, n, err)
		}
	}
}
