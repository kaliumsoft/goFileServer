package slm

import "testing"

func TestMirrorDestinationMigration(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "sample", "data", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, DestinationPrefix: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if !f.d.PG { // the trigger names the column dropped below
		if _, err = f.d.Exec(f.ctx, "DROP TRIGGER slm_source_file_gone"); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{"DROP TABLE slm_policy_destinations", "ALTER TABLE mounts DROP COLUMN subpath", "ALTER TABLE slm_plans DROP COLUMN obsolete_at", "ALTER TABLE slm_plans DROP COLUMN policy_json", "ALTER TABLE filecache DROP COLUMN sha256", "DROP INDEX filecache_etag", "DROP INDEX slm_generations_etag", "DROP INDEX slm_generations_file", "ALTER TABLE slm_generations DROP COLUMN source_file_id", "ALTER TABLE slm_policies DROP COLUMN trash_days", "ALTER TABLE slm_plans DROP COLUMN decision_count", "ALTER TABLE slm_copies DROP COLUMN deleted_at", "ALTER TABLE slm_copies DROP COLUMN checked_at", "ALTER TABLE slm_copies DROP COLUMN quarantine_reason", "UPDATE slm_policies SET minimum_copies=3", "UPDATE meta SET v='27' WHERE k='schema_version'"} {
		if _, err = f.d.Exec(f.ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err = f.d.Migrate(f.ctx); err != nil {
		t.Fatal(err)
	}
	got, err := LoadPolicy(f.ctx, f.d, p.ID)
	if err != nil || len(got.Destinations) != 1 || got.Destinations[0] != (Destination{StorageID: f.destA, Prefix: "photos", Priority: 1, Role: "required"}) || got.MinimumCopies != 1 || got.ApprovedRevision != p.Revision || f.verifiedCopies(t, f.destA) != 1 {
		t.Fatalf("migration: %+v %v", got, err)
	}
}

func TestMirrorDestinationBackfill(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "one", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	p.Destinations = append(p.Destinations, Destination{StorageID: f.destB, Prefix: "/more/", Priority: 2, Role: "secondary"})
	p.MinimumCopies = 2
	p, err = SavePolicy(f.ctx, f.d, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = mirrorPage(f.ctx, f.d, p); err == nil {
		t.Fatal("unapproved edit copied")
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	p.Destinations[0].Priority, p.Destinations[1].Priority = 2, 1
	p, err = SavePolicy(f.ctx, f.d, p)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var jobs, versions int
	if err = f.d.QueryRow(f.ctx, "SELECT COUNT(*),COUNT(DISTINCT generation_id) FROM slm_jobs WHERE policy_id=?", p.ID).Scan(&jobs, &versions); err != nil || jobs != 2 || versions != 1 || f.verifiedCopies(t, f.destB) != 1 {
		t.Fatalf("jobs=%d versions=%d err=%v", jobs, versions, err)
	}
	if _, err = SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA}); err == nil {
		t.Fatal("duplicate second destination accepted")
	}
}

func TestMirrorDestinationValidation(t *testing.T) {
	f := newMirrorFixture(t)
	for _, tc := range []struct {
		id      int64
		role    string
		minimum int
	}{{f.destA, "optional", 1}, {f.source, "secondary", 1}, {f.destB, "required", 1}, {f.destB, "optional", 3}, {f.destB, "unknown", 1}} {
		if _, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", MinimumCopies: tc.minimum, Destinations: []Destination{{StorageID: f.destA}, {StorageID: tc.id, Role: tc.role, Prefix: "other"}}}); err == nil {
			t.Fatalf("accepted %+v", tc)
		}
	}
}
func TestMirrorDetectsMissingDestination(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "one", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", Destinations: []Destination{{StorageID: f.destA}, {StorageID: f.destB, Role: "optional"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var key string
	if err = f.d.QueryRow(f.ctx, "SELECT object_key FROM slm_copies WHERE storage_id=?", f.destB).Scan(&key); err != nil {
		t.Fatal(err)
	}
	b, err := f.fs.Backend(f.ctx, f.destB)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Remove(f.ctx, key); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if _, err = f.d.Exec(f.ctx, "UPDATE slm_copies SET checked_at = 0"); err != nil {
		t.Fatal(err)
	}
	if err = w.checkDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.verifiedCopies(t, f.destB) != 0 {
		t.Fatal("missing destination counted")
	}
	if ok, err := w.RunOnce(f.ctx, "repair"); err != nil || !ok {
		t.Fatalf("repair: %v %v", ok, err)
	}
	if _, err = b.Stat(f.ctx, key); err != nil {
		t.Fatal(err)
	}
}
