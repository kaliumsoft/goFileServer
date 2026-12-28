package web

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/slm"
)

const (
	perfEvery = 5 * time.Second
	perfKeep  = 60 // five minutes of samples
)

type perfSample struct {
	cpu    float64 // percent of one core
	mem    uint64  // bytes held by the Go runtime
	db     db.Latency
	copied int64         // bytes sent to mirror and tier destinations
	span   time.Duration // time the sample covers
}

// The samples are about the whole process, so every handler shares them.
var (
	perfOnce          sync.Once
	perfMu            sync.Mutex
	perfSamples       []perfSample
	perfRequestErrors []perfRequestError
	perfStarted       = time.Now()
)

func startPerfSampler() {
	perfOnce.Do(func() {
		go func() {
			last, at := cpuTime(), time.Now()
			for range time.Tick(perfEvery) {
				now, used := time.Now(), cpuTime()
				span := now.Sub(at)
				addPerfSample(perfSample{cpu: 100 * float64(used-last) / float64(span), mem: memoryHeld(), db: db.TakeLatency(), copied: slm.TakeCopiedBytes(), span: span})
				last, at = used, now
			}
		}()
	})
}

func addPerfSample(s perfSample) {
	perfMu.Lock()
	defer perfMu.Unlock()
	if perfSamples = append(perfSamples, s); len(perfSamples) > perfKeep {
		perfSamples = perfSamples[len(perfSamples)-perfKeep:]
	}
}

func memoryHeld() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Sys - m.HeapReleased
}

type perfGraph struct {
	Title              string
	Now, Average, Peak string
	Points             string // SVG polyline in a 300x60 box, oldest first
}

func graph(title string, values []float64, format func(float64) string) perfGraph {
	if len(values) == 0 {
		return perfGraph{Title: title, Now: "collecting", Average: "collecting", Peak: "collecting"}
	}
	var sum, peak float64
	for _, v := range values {
		sum, peak = sum+v, max(peak, v)
	}
	var points strings.Builder
	for i, v := range values {
		// Newest on the right edge.
		x := 300 - float64(len(values)-1-i)*300/float64(perfKeep-1)
		y := 58.0
		if peak > 0 {
			y -= v / peak * 56
		}
		fmt.Fprintf(&points, "%.1f,%.1f ", x, y)
	}
	return perfGraph{Title: title, Now: format(values[len(values)-1]), Average: format(sum / float64(len(values))), Peak: format(peak), Points: points.String()}
}

type perfRate struct{ Window, Files, FilesPerSecond, BytesPerSecond string }

type perfQueries struct{ Window, Queries, PerSecond, P50, P95, P99 string }

// queryStats sums the newest samples covering window.
func queryStats(label string, samples []perfSample, window time.Duration) perfQueries {
	var l db.Latency
	var span time.Duration
	for i := len(samples) - 1; i >= 0 && span < window-perfEvery/2; i-- {
		l.Add(samples[i].db)
		span += samples[i].span
	}
	if span == 0 || l.Count() == 0 {
		return perfQueries{label, "0", "0", "-", "-", "-"}
	}
	ms := func(p float64) string {
		return fmt.Sprintf("%.2f ms", float64(l.Percentile(p))/float64(time.Millisecond))
	}
	return perfQueries{label, fmt.Sprint(l.Count()), fmt.Sprintf("%.0f", float64(l.Count())/span.Seconds()), ms(0.5), ms(0.95), ms(0.99)}
}

type perfJob struct {
	ID, Destination, Attempts       int64
	StartedAt, ErrorAt, Fingerprint string
	Action, Path, Size, Error       string
	EmptyStorage                    int64
}

type perfRequestError struct {
	At           time.Time
	Message      string
	EmptyStorage int64
}

// perfTransfer is one user's move, copy or delete. File names are left out: the tab is about load, not content.
type perfTransfer struct{ User, Op, Items, Files, Data string }

type perfData struct {
	BasePath                       string
	Transfers                      []perfTransfer
	Rescan                         string // progress of "Rescan all mounts"; "" when none runs
	CPU, Memory, QueryRate         perfGraph
	CopySpeed                      perfGraph
	Queries                        []perfQueries
	Goroutines, DBInUse, DBOpen    int
	Uptime, Remaining              string
	Pending, Running, Done, Failed int64
	Superseded                     int64 // failed jobs that need no action, not counted in Failed
	TrashWaiting                   int64 // mirror copies waiting to be moved to .trash/ (source deleted, still at destination)
	TrashInTrash                   int64 // mirror copies in .trash/ waiting to be purged
	TrashDue                       int64 // mirror copies past retention waiting to be purged
	TrashMovedLastHour             int64 // mirror copies moved to .trash/ in the last hour
	Rates                          []perfRate
	Active, Errors                 []perfJob
	RequestErrors                  []perfRequestError
}

// A copy can fail on the source as well as the destination. Only offer the
// marker for the storage identified by the disk check itself.
func emptyStorageID(message string) int64 {
	var id int64
	if strings.HasSuffix(message, " to accept it as it is") && strings.Contains(message, "accept-empty") {
		if _, err := fmt.Sscanf(message, "storage %d:", &id); err == nil && id > 0 {
			return id
		}
	}
	return 0
}

func recordPerfRequestError(err error) {
	e := perfRequestError{At: time.Now(), Message: err.Error(), EmptyStorage: emptyStorageID(err.Error())}
	perfMu.Lock()
	defer perfMu.Unlock()
	perfRequestErrors = append(perfRequestErrors, e)
	if len(perfRequestErrors) > 20 {
		perfRequestErrors = perfRequestErrors[len(perfRequestErrors)-20:]
	}
}

// perfStats reads this node's process figures and the job queue, which all nodes share.
// shortcut: the rate queries walk every finished job (about 100 ms at 200k); index (state, finished_at) if that shows.
func (h *Handler) perfStats(ctx context.Context) (*perfData, error) {
	perfMu.Lock()
	samples := append([]perfSample(nil), perfSamples...)
	requestErrors := append([]perfRequestError(nil), perfRequestErrors...)
	perfMu.Unlock()
	var cpu, mem, rate, speed []float64
	for _, s := range samples {
		cpu, mem = append(cpu, s.cpu), append(mem, float64(s.mem))
		if s.span > 0 {
			rate = append(rate, float64(s.db.Count())/s.span.Seconds())
			speed = append(speed, float64(s.copied)/s.span.Seconds())
		}
	}
	base := h.Files.DB
	pool := base.Stats()
	rescan := h.rescan.progress()
	if rescan == "" && h.rescan.get() == "Running" {
		rescan = "starting"
	}
	var transfers []perfTransfer
	for _, j := range h.jobs.running() {
		name := fmt.Sprintf("user %d", j.userID)
		if u, err := h.Auth.Users.ByID(ctx, j.userID); err == nil {
			name = u.Username
		}
		transfers = append(transfers, perfTransfer{User: name, Op: j.Op,
			Items: fmt.Sprintf("%d of %d", j.Done, j.Total), Files: fmt.Sprintf("%d of %d", j.FilesDone, j.Files),
			Data: sizeText(j.BytesDone) + " of " + sizeText(j.Bytes)})
	}
	d := &perfData{
		BasePath:      h.basePath(),
		RequestErrors: requestErrors,
		Transfers:     transfers,
		Rescan:        rescan,
		CPU:           graph(fmt.Sprintf("CPU (100%% = one of %d cores)", runtime.NumCPU()), cpu, func(v float64) string { return fmt.Sprintf("%.0f%%", v) }),
		Memory:        graph("Memory", mem, func(v float64) string { return sizeText(int64(v)) }),
		QueryRate:     graph("Database queries per second", rate, func(v float64) string { return fmt.Sprintf("%.0f", v) }),
		CopySpeed:     graph("Copy speed", speed, func(v float64) string { return sizeText(int64(v)) + "/s" }),
		Queries:       []perfQueries{queryStats("Last minute", samples, time.Minute), queryStats("Last 5 minutes", samples, 5*time.Minute)},
		Goroutines:    runtime.NumGoroutine(), DBInUse: pool.InUse, DBOpen: pool.OpenConnections,
		Uptime: time.Since(perfStarted).Round(time.Second).String(),
	}
	rows, err := base.Query(ctx, `SELECT state, COUNT(*), SUM(CASE WHEN last_error=? THEN 1 ELSE 0 END), SUM(CASE WHEN last_error=? THEN 1 ELSE 0 END) FROM slm_jobs GROUP BY state`, slm.SupersededMessage, slm.TierStoppedMessage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n, superseded, stopped int64
		if err := rows.Scan(&state, &n, &superseded, &stopped); err != nil {
			return nil, err
		}
		switch state {
		case "pending":
			d.Pending = n
		case "running":
			d.Running = n
		case "done":
			d.Done = n
		case "failed":
			d.Failed, d.Superseded = n-superseded-stopped, superseded
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Mirror trash progress: copies whose source was deleted but whose replica still sits at
	// its original destination key, copies already moved to .trash/ waiting to be purged, and
	// copies past their retention that the purge pass has not removed yet. These are handled by
	// the follower goroutine, not by slm_jobs, so they are invisible in the Pending count.
	var trashWaiting, trashInTrash int64
	if err := base.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c
		JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.deleted_at=0 AND g.source_storage_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM filecache f
			WHERE f.storage_id=g.source_storage_id AND f.path=g.source_path)`).Scan(&trashWaiting); err != nil {
		return nil, err
	}
	if err := base.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c
		JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.deleted_at>0 AND g.source_storage_id IS NOT NULL`).Scan(&trashInTrash); err != nil {
		return nil, err
	}
	d.TrashWaiting = trashWaiting
	d.TrashInTrash = trashInTrash
	// Copies past their retention: deleted_at + trash_days (days) has passed. time_scale=1
	// on production, so one policy day is 86400 seconds.
	now := time.Now().Unix()
	trashRows, err := base.Query(ctx, `SELECT c.deleted_at, p.trash_days FROM slm_copies c
		JOIN slm_generations g ON g.id=c.generation_id
		JOIN slm_jobs j ON j.generation_id=c.generation_id AND j.destination_id=c.storage_id AND j.object_key=c.object_key AND j.action='copy'
		JOIN slm_policy_destinations d ON d.policy_id=j.policy_id AND d.storage_id=c.storage_id AND d.prefix=j.destination_prefix
		JOIN slm_policies p ON p.id=j.policy_id
		WHERE c.deleted_at>0 AND g.source_storage_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	var trashDue int64
	for trashRows.Next() {
		var deletedAt, trashDays int64
		if err := trashRows.Scan(&deletedAt, &trashDays); err != nil {
			trashRows.Close()
			return nil, err
		}
		if deletedAt <= now-trashDays*86400 {
			trashDue++
		}
	}
	trashRows.Close()
	if err := trashRows.Err(); err != nil {
		return nil, err
	}
	d.TrashDue = trashDue
	// How many copies were moved to .trash/ in the last hour: progress of the follower.
	if err := base.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c
		JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.deleted_at>? AND g.source_storage_id IS NOT NULL`, now-3600).Scan(&d.TrashMovedLastHour); err != nil {
		return nil, err
	}
	var toCopy int64
	if err := base.QueryRow(ctx, `SELECT COALESCE(SUM(g.size),0) FROM slm_jobs j JOIN slm_generations g ON g.id=j.generation_id
		WHERE j.state IN ('pending','running') AND j.action='copy'`).Scan(&toCopy); err != nil {
		return nil, err
	}
	for _, w := range []struct {
		label   string
		seconds int64
	}{{"Last minute", 60}, {"Last 5 minutes", 300}} {
		var files, bytes int64
		if err := base.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(g.size),0) FROM slm_jobs j JOIN slm_generations g ON g.id=j.generation_id
			WHERE j.state='done' AND j.action='copy' AND j.finished_at>?`, time.Now().Unix()-w.seconds).Scan(&files, &bytes); err != nil {
			return nil, err
		}
		perSecond := float64(files) / float64(w.seconds)
		d.Rates = append(d.Rates, perfRate{w.label, fmt.Sprint(files), fmt.Sprintf("%.1f", perSecond), sizeText(bytes / w.seconds)})
		if w.seconds == 300 && files > 0 && d.Pending+d.Running > 0 {
			// The longer of the two estimates: a few big files take longer than their number says.
			left := float64(d.Pending+d.Running) / perSecond
			if bytes > 0 {
				left = max(left, float64(toCopy)/(float64(bytes)/float64(w.seconds)))
			}
			// The cap keeps a very slow rate within what a Duration holds.
			d.Remaining = time.Duration(min(left, 9e9) * float64(time.Second)).Round(time.Second).String()
		}
	}
	list := func(where, order string, limit int, errorsOnly bool, args ...any) ([]perfJob, error) {
		rowLimit := limit
		if errorsOnly {
			// shortcut: only the 1000 newest errors are searched, store the fingerprint on the job if more pile up
			rowLimit = 1000
		}
		rows, err := base.Query(ctx, `SELECT j.id, j.action, j.destination_id, j.attempts, g.source_path, g.size, j.last_error, j.started_at, j.finished_at, j.fence, COALESCE(a.fingerprint, '')
			FROM slm_jobs j JOIN slm_generations g ON g.id=j.generation_id LEFT JOIN slm_job_error_ack a ON a.job_id=j.id WHERE `+where+` ORDER BY `+order+` LIMIT ?`, append(args, rowLimit)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []perfJob
		for len(out) < limit && rows.Next() {
			var j perfJob
			var size int64
			var started, finished int64
			var ack string
			var fence int64
			if err := rows.Scan(&j.ID, &j.Action, &j.Destination, &j.Attempts, &j.Path, &size, &j.Error, &started, &finished, &fence, &ack); err != nil {
				return nil, err
			}
			if errorsOnly {
				j.Fingerprint = failureFingerprint(j.ID, fence, j.Attempts, finished, j.Error)
				if ack == j.Fingerprint {
					continue
				}
			}
			j.Size = sizeText(size)
			if started > 0 {
				j.StartedAt = time.Unix(started, 0).UTC().Format(time.RFC3339)
			}
			if finished > 0 {
				j.ErrorAt = time.Unix(finished, 0).UTC().Format(time.RFC3339)
			}
			j.EmptyStorage = emptyStorageID(j.Error)
			out = append(out, j)
		}
		return out, rows.Err()
	}
	if d.Active, err = list(`j.state='running'`, `j.id`, 20, false); err != nil {
		return nil, err
	}
	if d.Errors, err = list(`j.state IN ('failed','pending') AND j.last_error<>'' AND j.last_error NOT IN (?,?)`, `j.finished_at DESC, j.id DESC`, 10, true, slm.SupersededMessage, slm.TierStoppedMessage); err != nil {
		return nil, err
	}
	return d, nil
}

// perfFragment is the part of the Performance tab the page reloads by itself.
func (h *Handler) perfFragment(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !id.User.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	d, err := h.perfStats(r.Context())
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	render(w, http.StatusOK, "perf", d)
}

func (h *Handler) ackJobErrorHandler(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !id.User.IsAdmin || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := h.ackJobError(r); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d, err := h.perfStats(r.Context())
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	render(w, http.StatusOK, "perf-errors", d)
}

// Only the posted fingerprints are acknowledged, so an error the admin has not seen stays visible.
func (h *Handler) ackAllJobErrorsHandler(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !id.User.IsAdmin || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d, err := h.perfStats(r.Context())
	if err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	shown := r.PostForm["failure"]
	for _, j := range d.Errors {
		if !slices.Contains(shown, j.Fingerprint) {
			continue
		}
		if err := h.saveJobErrorAck(r.Context(), j.ID, j.Fingerprint); err != nil {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
	}
	if d, err = h.perfStats(r.Context()); err != nil {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	render(w, http.StatusOK, "perf-errors", d)
}

// A retry can report the same message in the same second.
func failureFingerprint(id, fence, attempts, finished int64, message string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%d:%d:%s", id, fence, attempts, finished, message))))
}

func (h *Handler) ackJobError(r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var fence, attempts, finished int64
	var message string
	err = h.Files.DB.QueryRow(ctx, `SELECT fence, attempts, finished_at, last_error FROM slm_jobs
 WHERE id=? AND state IN ('failed','pending') AND last_error<>''`, id).Scan(&fence, &attempts, &finished, &message)
	if err != nil {
		return err
	}
	token := failureFingerprint(id, fence, attempts, finished, message)
	if token != r.PostFormValue("failure") {
		return fmt.Errorf("The job error changed. Review the latest error before acknowledging it.")
	}
	return h.saveJobErrorAck(ctx, id, token)
}

func (h *Handler) saveJobErrorAck(ctx context.Context, id int64, fingerprint string) error {
	_, err := h.Files.DB.Exec(ctx, `INSERT INTO slm_job_error_ack (job_id,fingerprint) VALUES (?,?)
 ON CONFLICT (job_id) DO UPDATE SET fingerprint=excluded.fingerprint`, id, fingerprint)
	return err
}
