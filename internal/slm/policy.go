package slm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"path"
	"sort"
	"strings"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/files"
)

// Policy describes one deterministic placement rule.
type Policy struct {
	Destinations                       []Destination `json:"destinations,omitempty"`
	ID                                 int64
	Revision                           int64
	Enabled                            bool
	SourceScope                        string
	Priority                           int
	StorageID                          int64
	DestinationID                      int64
	DestinationPrefix                  string
	ApprovedRevision, Cursor, LastScan int64
	ScanError                          string
	Health                             string
	Retained                           []Retained // copies left on removed destinations
	Breaking                           string
	Deleting                           bool
	Deleted                            bool
	PathPrefix                         string
	Glob                               string
	Exclude                            []string
	SizeGTE                            int64
	Action                             string
	Selector                           Selector
	MinimumCopies                      int
	GraceDays                          int
	TrashDays                          int // mirror: days to keep copies of deleted files; -1 none, 0 for good
	AutoRecover                        bool
}

type Selector struct {
	All     []Selector `json:"all,omitempty"`
	Any     []Selector `json:"any,omitempty"`
	Glob    string     `json:"glob,omitempty"`
	SizeGTE int64      `json:"size_gte,omitempty"`
}

type Decision struct {
	EntryID  int64  `json:"entry_id"`
	Storage  int64  `json:"storage_id"`
	Path     string `json:"path"`
	Action   string `json:"action"`
	Priority int    `json:"priority"`
	Size     int64  `json:"-"` // for Simulate; not stored and not part of the digest
}

type Plan struct {
	ID             int64
	PolicyID       int64
	PolicyRevision int64
	ScopeDigest    string
	Decisions      []Decision
}

// LoadError marks a failure to read the file list, so that it is not reported as a fault of the policy.
type LoadError struct{ Err error }

func (e LoadError) Error() string { return e.Err.Error() }
func (e LoadError) Unwrap() error { return e.Err }

// PolicyEntries streams, ordered by id, the files p can match. SQL only narrows the set: matches stays the authority.
// The consumer must not query while it ranges: SQLite may have only one connection.
func PolicyEntries(ctx context.Context, d *db.DB, p Policy) iter.Seq2[files.Entry, error] {
	query := `SELECT id, storage_id, path, is_dir, size FROM filecache WHERE is_dir = FALSE AND storage_id NOT IN (SELECT id FROM storages WHERE kind = 'removed')`
	var args []any
	if p.SourceScope == "storage" {
		query += ` AND storage_id = ?`
		args = append(args, p.StorageID)
	}
	if p.PathPrefix != "" {
		// The path itself, or below it in byte order ('0' follows '/'). Unlike LIKE, nothing needs escaping.
		dir := strings.TrimSuffix(p.PathPrefix, "/")
		query += ` AND (path = ? OR (path >= ? AND path < ?))`
		args = append(args, p.PathPrefix, dir+"/", dir+"0")
	}
	return func(yield func(files.Entry, error) bool) {
		fail := func(err error) { yield(files.Entry{}, LoadError{err}) }
		rows, err := d.Query(ctx, query+` ORDER BY id`, args...)
		if err != nil {
			fail(err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var e files.Entry
			if err := rows.Scan(&e.ID, &e.StorageID, &e.Path, &e.IsDir, &e.Size); err != nil {
				fail(err)
				return
			}
			if !yield(e, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			fail(err)
		}
	}
}

// writeDecisions writes what json.Marshal gives for a non-nil list, one decision at a time.
// Stored plans are approved against the digest of these bytes, so they must not change.
func writeDecisions(w io.Writer, decisions []Decision) error {
	sep := "["
	for i := range decisions {
		b, err := json.Marshal(&decisions[i])
		if err != nil {
			return err
		}
		io.WriteString(w, sep) // a hash and a strings.Builder never fail
		w.Write(b)
		sep = ","
	}
	if len(decisions) == 0 {
		io.WriteString(w, sep)
	}
	_, err := io.WriteString(w, "]")
	return err
}

// Evaluate keeps only the decisions, ordered by path, not the entries.
func Evaluate(entries iter.Seq2[files.Entry, error], policies []Policy) ([]Decision, error) {
	decisions := []Decision{} // never nil: "[]" in the digest and in the API
	for entry, err := range entries {
		if err != nil {
			return nil, err
		}
		var selected *Policy
		type target struct {
			id     int64
			prefix string
		}
		mirrorByDestination := map[target]int64{}
		for i := range policies {
			p := &policies[i]
			if !matches(*p, entry) {
				continue
			}
			if p.Action == "mirror" {
				for _, dst := range p.targets() {
					if other, ok := mirrorByDestination[target{dst.StorageID, dst.Prefix}]; ok {
						return nil, fmt.Errorf("object %s matches mirror policies %d and %d for destination %d", entry.Path, other, p.ID, dst.StorageID)
					}
					mirrorByDestination[target{dst.StorageID, dst.Prefix}] = p.ID
				}
			}
			if selected == nil || p.Priority > selected.Priority || (p.Priority == selected.Priority && specificity(*p) > specificity(*selected)) {
				selected = p
				continue
			}
			if p.Priority == selected.Priority && specificity(*p) == specificity(*selected) && p.Action != selected.Action {
				return nil, fmt.Errorf("conflicting policies for %s", entry.Path)
			}
		}
		if selected != nil {
			decisions = append(decisions, Decision{EntryID: entry.ID, Storage: entry.StorageID, Path: entry.Path, Action: selected.Action, Priority: selected.Priority, Size: entry.Size})
		}
	}
	sort.Slice(decisions, func(i, j int) bool { return decisions[i].Path < decisions[j].Path })
	return decisions, nil
}

func BuildPlan(policy Policy, entries iter.Seq2[files.Entry, error]) (Plan, error) {
	decisions, err := Evaluate(entries, []Policy{policy})
	if err != nil {
		return Plan{}, err
	}
	b, err := json.Marshal(struct {
		Policy    Policy
		Decisions []Decision
	}{policy.settings(), decisions})
	if err != nil {
		return Plan{}, err
	}
	h := sha256.Sum256(b)
	return Plan{PolicyID: policy.ID, PolicyRevision: policy.Revision, ScopeDigest: hex.EncodeToString(h[:]), Decisions: decisions}, nil
}

// settings is the policy as configured, without state that changes while it runs, for the plan digest.
func (p Policy) settings() Policy {
	p.Revision, p.ApprovedRevision, p.Cursor, p.LastScan = 0, 0, 0, 0
	p.Enabled, p.Deleting, p.Deleted = false, false, false
	p.ScanError, p.Health, p.Breaking, p.Retained = "", "", "", nil
	p.Destinations = append([]Destination(nil), p.Destinations...)
	for i := range p.Destinations {
		p.Destinations[i].Health = ""
	}
	if len(p.Exclude) == 0 {
		p.Exclude = nil
	}
	return p
}

func (p Plan) Approve(policy Policy, entries iter.Seq2[files.Entry, error]) error {
	if policy.ID != p.PolicyID || policy.Revision != p.PolicyRevision {
		return fmt.Errorf("stale policy plan")
	}
	current, err := BuildPlan(policy, entries)
	if err != nil {
		return err
	}
	if current.ScopeDigest != p.ScopeDigest {
		return fmt.Errorf("stale policy plan")
	}
	return nil
}

func matches(p Policy, e files.Entry) bool {
	if e.IsDir || (p.SourceScope == "storage" && p.StorageID != e.StorageID) || (p.SizeGTE > 0 && e.Size < p.SizeGTE) {
		return false
	}
	if p.PathPrefix != "" && (e.Path != p.PathPrefix && !strings.HasPrefix(e.Path, strings.TrimSuffix(p.PathPrefix, "/")+"/")) {
		return false
	}
	if p.Glob != "" {
		if !matchGlob(p.Glob, e.Path) {
			return false
		}
	}
	for _, pattern := range p.Exclude {
		if matchGlob(pattern, e.Path) {
			return false
		}
	}
	return p.Action != "" && matchesSelector(p.Selector, e)
}

func matchesSelector(s Selector, e files.Entry) bool {
	if s.Glob != "" {
		if !matchGlob(s.Glob, e.Path) {
			return false
		}
	}
	if s.SizeGTE > 0 && e.Size < s.SizeGTE {
		return false
	}
	for _, child := range s.All {
		if !matchesSelector(child, e) {
			return false
		}
	}
	if len(s.Any) > 0 {
		for _, child := range s.Any {
			if matchesSelector(child, e) {
				return true
			}
		}
		return false
	}
	return true
}

func matchGlob(pattern, name string) bool {
	ok, _ := path.Match(pattern, name)
	if ok {
		return true
	}
	if !strings.Contains(pattern, "/") {
		ok, _ = path.Match(pattern, path.Base(name))
	}
	return ok
}

func specificity(p Policy) int { return len(p.PathPrefix) + len(p.Glob) }

// Summary describes the policy in one line for hover text in the admin.
func (p Policy) Summary() string {
	title := map[string]string{"mirror": "Mirror", "tier": "Tier", "retire": "Retire"}[p.Action]
	match := "all files"
	switch {
	case p.Glob != "":
		match = "files named " + p.Glob
	case p.PathPrefix != "":
		match = "files under " + p.PathPrefix
	}
	source := "any storage"
	switch p.SourceScope {
	case "home":
		source = "home storages"
	case "storage":
		source = fmt.Sprintf("storage #%d", p.StorageID)
	}
	dest := ""
	if p.Action != "retire" {
		dest = fmt.Sprintf(" to storage #%d", p.DestinationID)
	}
	paused := ""
	if !p.Enabled {
		paused = " (paused)"
	}
	return fmt.Sprintf("%s %s from %s%s, %d verified copies, priority %d, grace %d days%s",
		title, match, source, dest, p.MinimumCopies, p.Priority, p.GraceDays, paused)
}
