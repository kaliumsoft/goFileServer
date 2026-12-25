package slm

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// copiedTier has a verified tier copy of a.txt and b.txt, with their bytes still on the source or already released.
func copiedTier(t *testing.T, released bool) tierFixture {
	t.Helper()
	f := newTier(t, nil)
	f.put(t, "b.txt", "two", 10)
	f.pass(t)
	f.age(t, tenDays)
	if released {
		f.pass(t)
	} else {
		if err := f.w.tier(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.copy(t)
	}
	if f.onSource("a.txt") == released {
		t.Fatalf("a.txt on source: %v", !released)
	}
	return f
}

// tierObject returns the id of the tier copy of name and where its object is on disk.
func (f tierFixture) tierObject(t *testing.T, name string) (int64, string) {
	t.Helper()
	var id int64
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT c.id,c.object_key FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.role='tier' AND g.source_path=?`, name).Scan(&id, &key); err != nil {
		t.Fatal(err)
	}
	return id, filepath.Join(f.fs.DataDir, "mirror-a", filepath.FromSlash(key))
}

func (f tierFixture) state(t *testing.T, id int64) (s string) {
	t.Helper()
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_copies WHERE id=?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRestoreTierCopyFromSource(t *testing.T) {
	for _, damage := range []string{"removed", "changed"} {
		t.Run(damage, func(t *testing.T) {
			f := copiedTier(t, false)
			id, object := f.tierObject(t, "a.txt")
			var err error
			if damage == "removed" {
				err = os.Remove(object)
			} else {
				err = os.WriteFile(object, []byte("bad"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			f.exec(t, `UPDATE slm_copies SET state='quarantined', quarantine_reason='x' WHERE id=?`, id)
			if err := f.w.RestoreTierCopy(f.ctx, id); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(object); err != nil || string(got) != "one" {
				t.Fatalf("object %q, %v", got, err)
			}
			if list, err := ListQuarantined(f.ctx, f.d, 0, 0); err != nil || len(list.Rows) != 0 || f.state(t, id) != "verified" {
				t.Fatalf("still quarantined: %+v %v", list, err)
			}
			if err := f.w.RestoreTierCopy(f.ctx, id); !errors.Is(err, errNotQuarantinedTier) {
				t.Fatalf("restore of a verified copy: %v", err)
			}
		})
	}
}

func TestRestoreTierCopyWithoutSource(t *testing.T) {
	f := copiedTier(t, true)
	id, object := f.tierObject(t, "a.txt")
	if err := os.WriteFile(object, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE slm_copies SET state='quarantined' WHERE id=?`, id)
	err := f.w.RestoreTierCopy(f.ctx, id)
	if err == nil || err.Error() != "source not available" || f.state(t, id) != "quarantined" {
		t.Fatalf("restore: %v, state %s", err, f.state(t, id))
	}
	if got, err := os.ReadFile(object); err != nil || string(got) != "bad" {
		t.Fatalf("object was touched: %q, %v", got, err)
	}
}

// A source file that no longer has the recorded bytes is no source.
func TestRestoreTierCopyRefusesChangedSource(t *testing.T) {
	f := copiedTier(t, false)
	id, object := f.tierObject(t, "a.txt")
	if err := os.WriteFile(object, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.fs.DataDir, "source", "a.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE slm_copies SET state='quarantined' WHERE id=?`, id)
	if err := f.w.RestoreTierCopy(f.ctx, id); !errors.Is(err, errSourceUnavailable) {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(object); err != nil || string(got) != "bad" {
		t.Fatalf("object was touched: %q, %v", got, err)
	}
}

func TestDiscardTierCopyOnlyTheSelectedOne(t *testing.T) {
	f := copiedTier(t, true)
	a, objectA := f.tierObject(t, "a.txt")
	b, objectB := f.tierObject(t, "b.txt")
	if err := f.w.DiscardTierCopy(f.ctx, a); !errors.Is(err, errNotQuarantinedTier) {
		t.Fatalf("discard of a verified copy: %v", err)
	}
	f.exec(t, `UPDATE slm_copies SET state='quarantined' WHERE id IN (?,?)`, a, b)
	if err := f.w.DiscardTierCopy(f.ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(objectA); !os.IsNotExist(err) {
		t.Fatalf("discarded object: %v", err)
	}
	if _, err := os.Lstat(objectB); err != nil {
		t.Fatalf("other object: %v", err)
	}
	if f.count(t, `SELECT COUNT(*) FROM slm_copies WHERE id=?`, a) != 0 || f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE path='a.txt'`) != 0 {
		t.Fatal("tier record of a.txt left")
	}
	page, err := ListQuarantined(f.ctx, f.d, 0, 0)
	list := page.Rows
	if err != nil || len(list) != 1 || list[0].ID != b || f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE path='b.txt'`) != 1 {
		t.Fatalf("after discard: %+v, %v", list, err)
	}
}

func TestQuarantineRestoresTierCopyItself(t *testing.T) {
	for _, released := range []bool{false, true} {
		name, want := "source present", "verified"
		if released {
			name, want = "source gone", "quarantined"
		}
		t.Run(name, func(t *testing.T) {
			f := copiedTier(t, released)
			id, object := f.tierObject(t, "a.txt")
			if err := os.WriteFile(object, []byte("bad"), 0o600); err != nil {
				t.Fatal(err)
			}
			f.exec(t, `UPDATE slm_copies SET checked_at = 0`)
			var lines bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&lines, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })
			if err := f.w.checkDue(f.ctx); err != nil {
				t.Fatal(err)
			}
			if s := f.state(t, id); s != want {
				t.Fatalf("state %s, want %s", s, want)
			}
			if !strings.Contains(lines.String(), ` user=system copy=`) {
				t.Errorf("no system actor: %s", lines.String())
			}
			body := map[string]string{"verified": "one", "quarantined": "bad"}[want]
			if got, err := os.ReadFile(object); err != nil || string(got) != body {
				t.Fatalf("object %q, %v", got, err)
			}
		})
	}
}

// Only the check that takes a copy out of use restores it: a copy that is still bad is left to the admin.
func TestQuarantineRestoresTierCopyOnce(t *testing.T) {
	f := copiedTier(t, false)
	id, object := f.tierObject(t, "a.txt")
	if err := os.WriteFile(object, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE slm_copies SET state='quarantined', checked_at=0 WHERE id=?`, id)
	if err := f.w.checkDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(object); err != nil || string(got) != "bad" || f.state(t, id) != "quarantined" {
		t.Fatalf("restored again: %q, %v", got, err)
	}
}
