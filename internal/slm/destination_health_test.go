package slm

import (
	"strings"
	"testing"
)

func TestPopulateMirrorHealth(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "hello", 10)
	f.put(t, "other.bin", "excluded", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", Glob: "*.txt", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	p.Enabled = true
	p.MinimumCopies = 1
	p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, Role: "optional"}, {StorageID: f.destB, Priority: 2, Role: "secondary"}}
	check := func(want string) {
		t.Helper()
		if err := populateMirrorHealth(f.ctx, f.d, &p); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(p.Health, want) {
			t.Fatalf("want %q, got %q", want, p.Health)
		}
	}
	check("protected · 1/1 protected")
	if !strings.Contains(p.Destinations[0].Health, "1 files (5 bytes)") {
		t.Fatal(p.Destinations)
	}
	p.Destinations[1].Role = "optional"
	check("protected · 1/1 protected")
	p.MinimumCopies = 2
	check("under-replicated · 0/1 protected")
	p.MinimumCopies = 1
	p.Destinations[1].Role = "required"
	check("degraded · 0/1 protected")
	p.Destinations = p.Destinations[:1]
	check("healthy")
	if _, err := f.d.Exec(f.ctx, `UPDATE slm_jobs SET state='pending',last_error='offline',next_run=100 WHERE policy_id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	check("degraded")
	if h := p.Destinations[0].Health; !strings.Contains(h, "1 pending · 1 failures") || !strings.Contains(h, "next retry due now") {
		t.Fatal(h)
	}
	if _, err := f.d.Exec(f.ctx, `UPDATE slm_jobs SET last_error='',next_run=0 WHERE policy_id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	check("healthy")
	if h := p.Destinations[0].Health; !strings.Contains(h, "next retry due now") {
		t.Fatal(h)
	}
	f.put(t, "a.txt", "changed", 20)
	check("unprotected · 0/1 protected")
	p.Enabled = false
	check("paused")
}

// A deleted file stays in filecache under the trash until the trash is emptied. Its mirror copy moves to the
// mirror's .trash/, so the status must not count it as an unprotected file.
func TestMirrorHealthLeavesOutTrash(t *testing.T) {
	f := newMirrorFixture(t)
	f.put(t, "a.txt", "hello", 10)
	f.put(t, "b.txt", "world", 10)
	p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	var uid int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO users (username, display_name, home_storage_id, created_at) VALUES ('u','u',?,0) RETURNING id`, f.source).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fs.Trash(f.ctx, followupEntry(t, f, "a.txt"), uid, "a.txt"); err != nil {
		t.Fatal(err)
	}
	p.Enabled = true
	p.Destinations = []Destination{{StorageID: f.destA, Priority: 1, Role: "optional"}}
	if err := populateMirrorHealth(f.ctx, f.d, &p); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.Health, "healthy · 1/1 protected") {
		t.Fatal(p.Health)
	}
}
