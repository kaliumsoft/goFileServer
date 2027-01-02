package web

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"kaliumstorage/internal/slm"
)

func TestSLMAdminPolicyAPI(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/api/admin/slm/policies", nil, true); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin policy list: %d", w.Code)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if w := e.request("GET", "/api/admin/slm/policies", nil, true); w.Code != http.StatusOK || w.Body.String() != "[]\n" {
		t.Fatalf("empty policy list: %d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies", strings.NewReader(`{"action":"tier","glob":"*.jpg","minimum_copies":2,"destination_storage_id":1}`))
	r.AddCookie(e.cookie)
	r.Header.Set("Origin", "http://example.test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Action":"tier"`) {
		t.Fatalf("policy save: %d %s", w.Code, w.Body)
	}
}

func TestSLMAdminPolicyFormRedirectsAndAcceptsPrefix(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies", strings.NewReader("action=tier&path_prefix=photos&grace_days=14&destination_storage_id=1"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(e.cookie)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin?tab=slm" {
		t.Fatalf("form save: %d location=%q body=%s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
}

func TestSLMAdminEditsPolicyAndRemovesPendingPreview(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	var policyID int64
	if err := e.files.DB.QueryRow(t.Context(), `INSERT INTO slm_policies (revision, enabled, priority, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies, grace_days, trash_days) VALUES (1, TRUE, 0, 'old', '', '[]', 0, 'tier', '{}', 1, 14, 0) RETURNING id`).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies/"+strconv.FormatInt(policyID, 10), strings.NewReader("action=mirror&glob=*.jpg&priority=2&minimum_copies=1&grace_days=14&destination_storage_id=1"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(e.cookie)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("edit policy: %d %s", w.Code, w.Body.String())
	}
	var glob, prefix string
	if err := e.files.DB.QueryRow(t.Context(), `SELECT glob, path_prefix FROM slm_policies WHERE id = ?`, policyID).Scan(&glob, &prefix); err != nil || glob != "*.jpg" || prefix != "" {
		t.Fatalf("edited policy: glob=%q prefix=%q err=%v", glob, prefix, err)
	}
	var trashDays int
	if err := e.files.DB.QueryRow(t.Context(), `SELECT trash_days FROM slm_policies WHERE id = ?`, policyID).Scan(&trashDays); err != nil || trashDays != 0 {
		t.Fatalf("an edit without trash_days changed it to %d: %v", trashDays, err)
	}
	var planID int64
	if err := e.files.DB.QueryRow(t.Context(), `INSERT INTO slm_plans (policy_id, policy_revision, scope_digest, summary) VALUES (?, 1, 'digest', '[]') RETURNING id`, policyID).Scan(&planID); err != nil {
		t.Fatal(err)
	}
	r = httptest.NewRequest("POST", "http://example.test/api/admin/slm/plans/"+strconv.FormatInt(planID, 10)+"/delete", nil)
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(e.cookie)
	w = httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("delete preview: %d %s", w.Code, w.Body.String())
	}
}

func TestSLMAdminMirrorDestinations(t *testing.T) {
	e := browserServer(t, "")
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(t.Context(), `INSERT INTO storages (id,kind,config,slm_only) VALUES (91,'local','{}',TRUE),(92,'local','{}',TRUE)`); err != nil {
		t.Fatal(err)
	}
	post := func(path, content, body string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", content)
		r.Header.Set("Origin", "http://example.test")
		r.AddCookie(e.cookie)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("save: %d %s", w.Code, w.Body)
		}
	}
	post("", "application/json", `{"action":"mirror","minimum_copies":1,"destinations":[{"storage_id":92,"prefix":"two","priority":2,"role":"optional"},{"storage_id":91,"prefix":"one","priority":1,"role":"required"}]}`, 200)
	var id int64
	if err := e.files.DB.QueryRow(t.Context(), `SELECT policy_id FROM slm_policy_destinations WHERE priority=1 AND storage_id=91 AND prefix='one'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	page := e.request("GET", "/admin?tab=slm", nil, true)
	for _, part := range []string{`value="two"`, `value="optional" selected`, `Add destination`} {
		if !strings.Contains(page.Body.String(), part) {
			t.Errorf("missing %s", part)
		}
	}
	path := "/" + strconv.FormatInt(id, 10)
	body := "action=mirror&destination_storage_id=92&destination_prefix=two&destination_role=required&destination_storage_id=91&destination_prefix=one&destination_role=required&minimum_copies="
	post(path, "application/x-www-form-urlencoded", body+"1", 400)
	post(path, "application/x-www-form-urlencoded", body+"3", 400)
	post(path, "application/x-www-form-urlencoded", body+"2", 303)
	var count int
	if err := e.files.DB.QueryRow(t.Context(), `SELECT COUNT(*) FROM slm_policy_destinations WHERE policy_id=? AND role='required' AND ((priority=1 AND storage_id=92) OR (priority=2 AND storage_id=91))`, id).Scan(&count); err != nil || count != 2 {
		t.Fatalf("reordered destinations: %d %v", count, err)
	}
	// A removed destination that still holds a copy gets its own Delete form.
	for _, q := range []string{
		`INSERT INTO slm_generations (id, size, sha256, created_at, state) VALUES (900, 5, '', 1, 'ready')`,
		`INSERT INTO slm_jobs (dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, policy_id, destination_prefix)
			SELECT 'gone', 900, 'copy', 91, 1, 'done', 0, 'gone/a', ?, 'gone'`,
		`INSERT INTO slm_copies (generation_id, storage_id, object_key, object_version, role, state) VALUES (900, 91, 'gone/a', '', 'replica', 'verified')`,
	} {
		var args []any
		if strings.Contains(q, "?") {
			args = append(args, id)
		}
		if _, err := e.files.DB.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	page = e.request("GET", "/admin?tab=slm", nil, true)
	for _, part := range []string{`/cleanup`, `value="gone"`, `1 copy, 5 bytes`, `1 retained replicas (5 bytes)`} {
		if !strings.Contains(page.Body.String(), part) {
			t.Errorf("missing %s", part)
		}
	}
}

// The source storage is chosen by name. A policy keeps its storage in the edit form when it left the list.
func TestSLMAdminSourceStorageList(t *testing.T) {
	e := browserServer(t, "")
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(t.Context(), `INSERT INTO storages (id,kind,config,slm_only) VALUES (90,'s3','{"Bucket":"photos","Endpoint":"s3.test","Secret":"hidden-key"}',FALSE),(91,'local','{"Root":"/backup"}',TRUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := slm.SavePolicy(t.Context(), e.files.DB, slm.Policy{Action: "mirror", SourceScope: "storage", StorageID: 90, DestinationID: 91, PathPrefix: "docs"}); err != nil {
		t.Fatal(err)
	}
	lists := func() []string {
		t.Helper()
		body := e.request("GET", "/admin?tab=slm", nil, true).Body.String()
		if strings.Contains(body, "hidden-key") {
			t.Fatal("the page shows a storage secret")
		}
		out := regexp.MustCompile(`(?s)<select[^>]* name="storage_id">.*?</select>`).FindAllString(body, -1)
		if len(out) != 2 {
			t.Fatalf("%d source lists, want the new and the edit form", len(out))
		}
		return out
	}
	got := lists()
	if !strings.Contains(got[0], `<option value="90">photos @ s3.test · s3 · storage #90</option>`) || strings.Contains(got[0], `value="91"`) {
		t.Errorf("new policy: %s", got[0])
	}
	if !strings.Contains(got[1], `<option value="90" selected>photos`) || strings.Count(got[1], "selected") != 1 {
		t.Errorf("edit policy: %s", got[1])
	}
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 90`); err != nil {
		t.Fatal(err)
	}
	if got = lists(); strings.Contains(got[0], `value="90"`) || !strings.Contains(got[1], `<option value="90" selected>Storage #90 (no longer a source storage)`) {
		t.Errorf("storage left the list: %v", got)
	}
}

func TestSLMAdminUnusedStorages(t *testing.T) {
	e := browserServer(t, "")
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(t.Context(), `INSERT INTO storages (id,kind,config,slm_only) VALUES (93,'local','{}',TRUE),(94,'removed','{"Bucket":"gone","Endpoint":"s3.test"}',TRUE),(95,'local','{}',TRUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := slm.SavePolicy(t.Context(), e.files.DB, slm.Policy{Action: "mirror", SourceScope: "any", DestinationID: 95}); err != nil {
		t.Fatal(err)
	}
	body := e.request("GET", "/admin?tab=slm", nil, true).Body.String()
	if !strings.Contains(body, `<option value="95"`) || strings.Contains(body, `<option value="93"`) || strings.Contains(body, `<option value="94"`) {
		t.Errorf("only the storage a policy uses is listed: %s", body)
	}
}

func TestSLMAdminPolicyJSON(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://example.test/api/admin/slm/policies", strings.NewReader(`{"action":"tier","glob":"*.jpg","minimum_copies":2,"destination_storage_id":1}`))
	r.AddCookie(e.cookie)
	r.Header.Set("Origin", "http://example.test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("policy save: %d %s", w.Code, w.Body)
	}
	if w := e.request("GET", "/api/admin/slm/policies/1", nil, true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Action":"tier"`) || !strings.Contains(w.Body.String(), `"Glob":"*.jpg"`) {
		t.Fatalf("policy json: %d %s", w.Code, w.Body)
	}
	if w := e.request("GET", "/api/admin/slm/policies/99", nil, true); w.Code != http.StatusNotFound {
		t.Fatalf("missing policy json: %d", w.Code)
	}
	if w := e.request("GET", "/api/admin/slm/policies/1", nil, false); w.Code == http.StatusOK {
		t.Fatalf("anonymous policy json served: %d", w.Code)
	}
}

func TestSLMAdminWorkerOffWarning(t *testing.T) {
	e := browserServer(t, "")
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{false, true} {
		e.web.SLMWorker = on
		body := e.request("GET", "/admin?tab=slm", nil, true).Body.String()
		for _, part := range []string{"The mirror worker is off.", "worker: true"} {
			if strings.Contains(body, part) == on {
				t.Errorf("worker on=%v: %q present=%v", on, part, on)
			}
		}
	}
}

// A paused mirror must not look busy or done, and the page must not poll for it.
func TestSLMAdminPausedMirrorStatus(t *testing.T) {
	e := browserServer(t, "")
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(t.Context(), `INSERT INTO storages (id,kind,config,slm_only) VALUES (91,'local','{}',TRUE)`); err != nil {
		t.Fatal(err)
	}
	p, err := slm.SavePolicy(t.Context(), e.files.DB, slm.Policy{Action: "mirror", DestinationID: 91})
	if err != nil {
		t.Fatal(err)
	}
	var plan int64
	if err := e.files.DB.QueryRow(t.Context(), `INSERT INTO slm_plans (policy_id,policy_revision,scope_digest,summary,approved_at,decision_count)
		VALUES (?,1,'digest','[]',1,1) RETURNING id`, p.ID).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE slm_policies SET approved_revision=revision`,
		`UPDATE slm_plans SET policy_json='{"Action":"mirror","DestinationID":91}'`,
		`INSERT INTO slm_generations (id,size,sha256,created_at,state) VALUES (900,5,'',1,'ready')`,
		`INSERT INTO slm_jobs (dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id,destination_prefix)
			SELECT 'slm-plan-` + strconv.FormatInt(plan, 10) + `-1',900,'copy',91,1,'pending',0,'a',id,'' FROM slm_policies`,
	} {
		if _, err := e.files.DB.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	rows := func() (policy, job string) {
		t.Helper()
		body := e.request("GET", "/admin?tab=slm", nil, true).Body.String()
		policy = regexp.MustCompile(`(?s)<td data-label="Status">.*?</tr>`).FindString(body)
		job = regexp.MustCompile(`(?s)<tr><td>` + strconv.FormatInt(plan, 10) + `</td>.*?</tr>`).FindString(body)
		if policy == "" || job == "" {
			t.Fatalf("rows missing: %s", body)
		}
		return
	}
	policy, job := rows()
	for _, part := range []string{`>Mirroring</span>`, `title="Stops all copying`, `>Pause policy</button>`} {
		if !strings.Contains(policy, part) {
			t.Errorf("running policy: missing %s", part)
		}
	}
	if !strings.Contains(job, `data-active>Initial copy running</span>`) {
		t.Errorf("running job: %s", job)
	}
	if err := slm.SetPolicyEnabled(t.Context(), e.files.DB, p.ID, false); err != nil {
		t.Fatal(err)
	}
	policy, job = rows()
	for _, part := range []string{`>Paused</span>`, `disabled title="Resume the policy`, `title="Continues with the waiting files and finds files that changed during the pause."`, `>Resume policy</button>`} {
		if !strings.Contains(policy, part) {
			t.Errorf("paused policy: missing %s", part)
		}
	}
	if !strings.Contains(job, `>Initial copy paused</span>`) || strings.Contains(job, "Running") || strings.Contains(job, "Finished") || strings.Contains(job, "data-active") {
		t.Errorf("paused job: %s", job)
	}
	p.TrashDays = 7
	if _, err := slm.SavePolicy(t.Context(), e.files.DB, p); err != nil {
		t.Fatal(err)
	}
	policy, job = rows()
	for _, part := range []string{`>Paused · edit not applied</span>`, `during the pause. It uses the old settings until you run a new job."`} {
		if !strings.Contains(policy, part) {
			t.Errorf("paused edited policy: missing %s", part)
		}
	}
	if !strings.Contains(job, `>Initial copy paused · old settings</span>`) {
		t.Errorf("paused edited job: %s", job)
	}
	// A job from before policy snapshots must not empty the tables.
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE slm_plans SET policy_json=''`); err != nil {
		t.Fatal(err)
	}
	if policy, _ = rows(); !strings.Contains(policy, `>Paused</span>`) {
		t.Errorf("policy without a snapshot: %s", policy)
	}
}

func TestSLMAdminRefusesRetirePolicy(t *testing.T) {
	e := browserServer(t, "")
	if _, err := e.files.DB.Exec(t.Context(), `UPDATE storages SET slm_only = TRUE WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(t.Context(), e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	refused := func(path string) {
		t.Helper()
		w := e.request("POST", path, strings.NewReader("action=retire&path_prefix=old&destination_storage_id=1"), true)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `policy action "retire" is not available: choose mirror or tier`) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	refused("/api/admin/slm/policies")
	p, err := slm.SavePolicy(t.Context(), e.files.DB, slm.Policy{Action: "tier", PathPrefix: "old", DestinationID: 1})
	if err != nil {
		t.Fatal(err)
	}
	refused("/api/admin/slm/policies/" + strconv.FormatInt(p.ID, 10))
	policies, err := slm.ListAllPolicies(t.Context(), e.files.DB)
	if err != nil || len(policies) != 1 || policies[0].Action != "tier" || policies[0].Revision != p.Revision {
		t.Fatalf("policies after refusals = %+v, err = %v", policies, err)
	}
}

func TestSLMAdminOldRetirePolicyHasNoEffectAndCanBeDeleted(t *testing.T) {
	e := browserServer(t, "")
	ctx := t.Context()
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := e.files.DB.QueryRow(ctx, `INSERT INTO slm_policies (revision, enabled, priority, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies, grace_days, trash_days) VALUES (1, TRUE, 0, 'old', '', '[]', 0, 'retire', '{}', 1, 14, 0) RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	policy := "/api/admin/slm/policies/" + strconv.FormatInt(id, 10)

	page := e.request("GET", "/admin?tab=slm", nil, true).Body.String()
	for _, want := range []string{
		"retire #" + strconv.FormatInt(id, 10) + "<",
		">No effect</span>",
		`action="` + policy + `"><select name="action" required><option value="" selected disabled></option><option value="mirror">Mirror</option><option value="tier">Tier</option></select>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("page lacks %q: %s", want, page)
		}
	}
	if strings.Contains(page, `value="retire"`) || strings.Contains(page, ">Enabled</span>") {
		t.Fatalf("page still offers retire or calls it enabled: %s", page)
	}

	p, err := slm.LoadPolicy(ctx, e.files.DB, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.files.DB.Exec(ctx, `INSERT INTO filecache (storage_id, path, name, is_dir, size, mtime, storage_mtime, etag) VALUES (?, 'old/a.txt', 'a.txt', FALSE, 1, 0, 0, 'e')`, e.user.HomeStorageID); err != nil {
		t.Fatal(err)
	}
	plan, err := slm.CreatePlan(ctx, e.files.DB, p, slm.PolicyEntries(ctx, e.files.DB, p))
	if err != nil {
		t.Fatal(err)
	}
	if err := slm.ApprovePlan(ctx, e.files.DB, plan.ID, p, slm.PolicyEntries(ctx, e.files.DB, p), e.user.ID); err != nil {
		t.Fatal(err)
	}
	if err := slm.EnqueueApprovedPlan(ctx, e.files.DB, plan.ID); err != nil {
		t.Fatal(err)
	}
	var jobs int
	if err := e.files.DB.QueryRow(ctx, `SELECT COUNT(*) FROM slm_jobs`).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("a retire policy queued %d jobs: %v", jobs, err)
	}

	for _, path := range []string{"/api/admin/slm/plans/" + strconv.FormatInt(plan.ID, 10) + "/delete", policy + "/delete", policy + "/purge"} {
		if w := e.request("POST", path, nil, true); w.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if policies, err := slm.ListAllPolicies(ctx, e.files.DB); err != nil || len(policies) != 0 {
		t.Fatalf("policies after purge = %+v, err = %v", policies, err)
	}
}
