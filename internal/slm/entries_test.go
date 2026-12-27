package slm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/dbtest"
	"ncclone/internal/files"
)

// Plans made before this code must still be approvable: digest and summary are those of json.Marshal of the whole list.
func TestPlanDigestAndSummaryAreThoseOfTheWholeList(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := d.Exec(ctx, `INSERT INTO storages (kind, config) VALUES ('local', '{}')`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(ctx, `INSERT INTO storages (id, kind, config, slm_only) VALUES (9, 'local', '{}', TRUE)`); err != nil {
		t.Fatal(err)
	}
	var entries []files.Entry
	names := []string{`q<a>&b.jpg`, "ünï/日本.jpg", `back\slash "quote".jpg`, "line\u2028sep.jpg", "bad\xffutf8.jpg", "tab\t.jpg"}
	for i := range 40 {
		names = append(names, fmt.Sprintf("dir/%02d.jpg", (i*7)%40))
	}
	for _, name := range names { // every path on two storages, so that sort.Slice has ties
		for storage := int64(1); storage <= 2; storage++ {
			entries = append(entries, files.Entry{ID: int64(len(entries) + 1), StorageID: storage, Path: name, Size: 1})
		}
	}
	if err := Pin(ctx, d, 1, 7, "dir/05.jpg"); err != nil {
		t.Fatal(err)
	}
	for _, glob := range []string{"*.jpg", "*.none"} {
		p, err := SavePolicy(ctx, d, Policy{Action: "tier", Glob: glob, DestinationID: 9})
		if err != nil {
			t.Fatal(err)
		}
		// As the code did it before: all matches in id order, sorted by path, then the pinned ones removed.
		all := []Decision{}
		for _, e := range entries {
			if glob == "*.jpg" {
				all = append(all, Decision{EntryID: e.ID, Storage: e.StorageID, Path: e.Path, Action: "tier"})
			}
		}
		sort.Slice(all, func(i, j int) bool { return all[i].Path < all[j].Path })
		want := slices.DeleteFunc(all, func(x Decision) bool { return x.Storage == 1 && x.Path == "dir/05.jpg" })
		b, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		plan, err := CreatePlan(ctx, d, p, seq(entries...))
		if err != nil {
			t.Fatal(err)
		}
		var summary string
		if err := d.QueryRow(ctx, `SELECT summary FROM slm_plans WHERE id=?`, plan.ID).Scan(&summary); err != nil {
			t.Fatal(err)
		}
		if summary != string(b) || plan.ScopeDigest != hex.EncodeToString(sum[:]) || len(plan.Decisions) != len(want) {
			t.Fatalf("%s: digest %s, %d decisions\nsummary %s\nwant    %s", glob, plan.ScopeDigest, len(plan.Decisions), summary, b)
		}
		if err := ApprovePlan(ctx, d, plan.ID, p, seq(entries...), 1); err != nil {
			t.Fatal(err)
		}
	}
}

func addFile(t *testing.T, d *db.DB, storage int64, path string) {
	t.Helper()
	if _, err := d.Exec(context.Background(), `INSERT INTO filecache (storage_id, path, name, is_dir, size, mtime, storage_mtime, etag)
		VALUES (?, ?, 'n', FALSE, 1, 0, 0, 'e')`, storage, path); err != nil {
		t.Fatal(err)
	}
}

// The SQL of PolicyEntries may only narrow: after matches, the result is that of reading every file.
func TestPolicyEntriesAgreeWithMatches(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"local", "local", "removed"} {
		if _, err := d.Exec(ctx, `INSERT INTO storages (kind, config) VALUES (?, '{}')`, kind); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{"a", "a/", "a/b", "a/b/c", "a/bc", "a/b0", "a/b.txt", "a0", "A/b", "a%", "a%/x", "ax/x", "a_", "a_/x",
		`a\`, `a\/x`, "ä", "ä/x", "ä/日", "äx", "a/b/", "/", "/x", "x"}
	var all []files.Entry
	for storage := int64(1); storage <= 3; storage++ {
		for _, path := range paths {
			addFile(t, d, storage, path)
			if storage != 3 {
				all = append(all, files.Entry{StorageID: storage, Path: path, Size: 1})
			}
		}
	}
	names := func(p Policy, in []files.Entry) (out []string) {
		for _, e := range in {
			if matches(p, e) {
				out = append(out, fmt.Sprintf("%d:%s", e.StorageID, e.Path))
			}
		}
		return out
	}
	for _, scope := range []string{"any", "home", "storage"} {
		for _, prefix := range append([]string{"", "a/b//", "a/b.txt/", "none"}, paths...) {
			p := Policy{Action: "tier", SourceScope: scope, StorageID: 2, PathPrefix: prefix}
			var got []files.Entry
			for e, err := range PolicyEntries(ctx, d, p) {
				if err != nil {
					t.Fatal(err)
				}
				if scope == "storage" && e.StorageID != 2 {
					t.Fatalf("storage scope read storage %d", e.StorageID)
				}
				got = append(got, e)
			}
			if have, want := names(p, got), names(p, all); !slices.Equal(have, want) {
				t.Errorf("scope %s prefix %q: %q, want %q", scope, prefix, have, want)
			}
			if prefix == "a/b" && len(got) > 3*len(names(p, all)) {
				t.Errorf("prefix %q was not narrowed: %d rows", prefix, len(got))
			}
		}
	}
}

// SQLite may have a single connection: no query may run while the file list is open.
func TestPlanNeedsOneConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "hello", 10)
	f.put(t, "b.txt", "hello", 10)
	for _, action := range []string{"mirror", "tier"} {
		p, err := SavePolicy(ctx, f.d, Policy{Action: action, DestinationID: f.destA, MinimumCopies: 1})
		if err != nil {
			t.Fatal(err)
		}
		f.d.SetMaxOpenConns(1)
		p.SourceScope, p.MinimumCopies = "home", 2
		if action == "tier" {
			p.SourceScope, p.MinimumCopies = "any", 1
		}
		plan, err := CreatePlan(ctx, f.d, p, PolicyEntries(ctx, f.d, p))
		if err != nil {
			t.Fatal(err)
		}
		if err := ApprovePlan(ctx, f.d, plan.ID, p, PolicyEntries(ctx, f.d, p), 1); err != nil {
			t.Fatal(err)
		}
		if err := EnqueueApprovedPlan(ctx, f.d, plan.ID); err != nil {
			t.Fatal(err)
		}
		f.d.SetMaxOpenConns(0)
	}
}

func TestEnqueueDamagedSummaryQueuesNothing(t *testing.T) {
	defer func(n int) { insertBatch = n }(insertBatch)
	insertBatch = 2
	f := newMirrorFixture(t)
	for i := range 5 {
		f.put(t, fmt.Sprintf("%d.txt", i), "hello", 10)
	}
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", Destinations: []Destination{
		{StorageID: f.destA, Priority: 1, Role: "required"}, {StorageID: f.destB, Priority: 2, Role: "secondary"}}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := CreatePlan(f.ctx, f.d, p, PolicyEntries(f.ctx, f.d, p))
	if err != nil {
		t.Fatal(err)
	}
	if err := ApprovePlan(f.ctx, f.d, plan.ID, p, PolicyEntries(f.ctx, f.d, p), 1); err != nil {
		t.Fatal(err)
	}
	var good string
	if err := f.d.QueryRow(f.ctx, `SELECT summary FROM slm_plans WHERE id=?`, plan.ID).Scan(&good); err != nil {
		t.Fatal(err)
	}
	third := strings.LastIndex(good, `"path":"2.txt"`)
	for name, summary := range map[string]string{
		"cut in the second batch": good[:third],
		"bad value":               good[:third] + strings.Replace(good[third:], `"2.txt"`, `2`, 1),
		"no closing bracket":      strings.TrimSuffix(good, "]"),
		"data after the list":     good + "x",
		"not a list":              "{}",
		"empty":                   "",
	} {
		if _, err := f.d.Exec(f.ctx, `UPDATE slm_plans SET summary=? WHERE id=?`, summary, plan.ID); err != nil {
			t.Fatal(err)
		}
		if err := EnqueueApprovedPlan(f.ctx, f.d, plan.ID); err == nil {
			t.Errorf("%s: no error", name)
		}
		var queued int
		if err := f.d.QueryRow(f.ctx, `SELECT (SELECT COUNT(*) FROM slm_jobs) + (SELECT COUNT(*) FROM slm_generations)`).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued != 0 {
			t.Fatalf("%s: %d rows queued", name, queued)
		}
	}
}

// A home policy takes home storages only, and a mirror never copies from a destination storage.
func TestPlanFiltersStorages(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`INSERT INTO storages (id, kind, config, slm_only) VALUES (1,'local','{}',FALSE), (2,'local','{}',FALSE), (3,'local','{}',TRUE)`,
		`INSERT INTO users (username, display_name, password_hash, is_admin, home_storage_id, created_at) VALUES ('u', 'u', 'x', FALSE, 1, 0)`} {
		if _, err := d.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for storage := int64(1); storage <= 3; storage++ {
		addFile(t, d, storage, "a")
	}
	for _, c := range []struct {
		action, scope string
		want          []int64
	}{{"mirror", "any", []int64{1, 2}}, {"mirror", "home", []int64{1}}, {"tier", "home", []int64{1}}, {"tier", "any", []int64{1, 2, 3}}} {
		p := Policy{Action: c.action, SourceScope: c.scope, DestinationID: 3}
		plan, err := BuildPinnedPlan(ctx, d, p, PolicyEntries(ctx, d, p))
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, decision := range plan.Decisions {
			got = append(got, decision.Storage)
		}
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s %s: storages %v, want %v", c.action, c.scope, got, c.want)
		}
	}
}

// A tier approval queues nothing, but a damaged summary is still an error.
func TestEnqueueDamagedTierSummaryFails(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "hello", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "tier", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := CreatePlan(f.ctx, f.d, p, PolicyEntries(f.ctx, f.d, p))
	if err != nil {
		t.Fatal(err)
	}
	if err := ApprovePlan(f.ctx, f.d, plan.ID, p, PolicyEntries(f.ctx, f.d, p), 1); err != nil {
		t.Fatal(err)
	}
	if err := EnqueueApprovedPlan(f.ctx, f.d, plan.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Exec(f.ctx, `UPDATE slm_plans SET summary='[{' WHERE id=?`, plan.ID); err != nil {
		t.Fatal(err)
	}
	if err := EnqueueApprovedPlan(f.ctx, f.d, plan.ID); err == nil {
		t.Fatal("accepted a damaged summary")
	}
}
