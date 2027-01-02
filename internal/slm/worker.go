package slm

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/storage"

	"go.opentelemetry.io/otel/metric"
)

var (
	slmJobs  = counter("ncclone.slm.jobs", metric.WithDescription("SLM jobs completed or failed"))
	slmBytes = counter("ncclone.slm.bytes", metric.WithUnit("By"), metric.WithDescription("bytes sent to destinations by SLM jobs"))
)

func counter(name string, options ...metric.Int64CounterOption) metric.Int64Counter {
	c, _ := otel.Meter("ncclone/slm").Int64Counter(name, options...)
	return c
}

var copiedBytes atomic.Int64

// TakeCopiedBytes returns the bytes sent to destinations since the last call and starts again. It has one caller, the sampler.
func TakeCopiedBytes() int64 { return copiedBytes.Swap(0) }

// countingReader counts bytes as a destination reads them. It has no other method, so it stays not seekable.
type countingReader struct {
	ctx    context.Context
	r      io.Reader
	action string
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		copiedBytes.Add(int64(n))
		slmBytes.Add(c.ctx, int64(n), metric.WithAttributes(attribute.String("action", c.action)))
	}
	return n, err
}

// countingPart also seeks, because the S3 client rewinds a part to send it again. Bytes sent again count again.
type countingPart struct {
	countingReader
	io.Seeker
}

// Worker copies one queued generation and publishes only a verified replica.
type Worker struct {
	claims *claimCache // set by drain; nil claims one job at a time
	Queue  Queue
	Files  *files.Service
	Lease  time.Duration
	// Parallel is how many copies to object stores are uploaded at once (0 = 1).
	Parallel int
	// CheckInterval is how often the background check runs (0 = 1h). RecheckAfter is the least time between two
	// read-backs of one replica per storage kind, "" for all kinds; negative = never, 0 or left out = the default of
	// recheck.
	CheckInterval time.Duration
	RecheckAfter  map[string]time.Duration
}

func (w Worker) Run(ctx context.Context, owner string) {
	var background sync.WaitGroup
	background.Go(func() { w.reconcile(ctx) })
	background.Go(func() { w.checkReplicas(ctx) })
	wake := make(chan struct{}, 1)
	follow := make(chan struct{}, 1) // one pending signal stands for any number of changes
	if w.Files.Changes != nil {
		background.Go(func() { w.watchLocal(ctx) })
		background.Go(func() { w.processChanges(ctx, wake, follow) })
	}
	background.Go(func() { w.follower(ctx, follow) })
	defer background.Wait()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		w.drain(ctx, owner)
		if err := resumeDeletions(ctx, w.Queue.DB); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "resume mirror deletion", "err", err)
		}
		if err := w.CleanupAbandoned(ctx, 24*time.Hour); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "SLM abandoned upload cleanup", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-t.C:
		}
	}
}

// drain runs ready jobs back to back until nothing is ready or claiming fails. This goroutine claims; up to Parallel
// copies to object stores run beside it and are committed one by one. Every other job runs alone. Local copies are
// staged under one deferred-fsync batch and committed after the batch is flushed.
func (w Worker) drain(ctx context.Context, owner string) {
	w.claims = &claimCache{}
	batch := w.newCopyBatch(ctx)
	type result struct {
		job *Job
		err error
	}
	results := make(chan result)
	running := map[*Job]copyTarget{}
	// A failed job already has a retry time. The other jobs of its destination wait for the next drain, so cached
	// ids, which may include them, are dropped.
	report := func(job *Job, err error) {
		if err == nil {
			return
		}
		slog.WarnContext(ctx, "mirror job failed; other destinations continue", "err", err)
		if (job.Action == "copy" || job.Action == "tier") && !errors.Is(err, ErrStaleJob) && !slices.Contains(w.claims.failed, job.DestinationID) {
			w.claims.failed = append(w.claims.failed, job.DestinationID)
			w.claims.ids = nil
		}
	}
	wait := func() {
		r := <-results
		delete(running, r.job)
		report(r.job, r.err)
	}
	for ctx.Err() == nil {
		// Wait for a free slot before claiming, so that a policy paused meanwhile gets no new copy.
		if len(running) >= max(w.Parallel, 1) {
			wait()
			continue
		}
		h, err := w.next(ctx, owner, batch)
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "mirror job claim failed", "err", err)
			}
			break
		}
		if h == nil {
			if len(running) == 0 {
				break
			}
			wait()
			continue
		}
		if h.job.Action == "copy" && w.objectStore(ctx, h.job.DestinationID) {
			if target, err := w.target(ctx, h.job); err == nil {
				// shortcut: a job that overlaps a running one holds back the jobs behind it; park it and claim on if
				// mirrors with interleaved jobs upload too slowly.
				for overlaps(running, target) {
					wait()
				}
				running[h.job] = target
				go func() { results <- result{h.job, w.run(ctx, h, batch)} }()
				continue
			}
		}
		for len(running) > 0 {
			wait()
		}
		report(h.job, w.run(ctx, h, batch))
		if len(batch.items) >= copyBatchSize {
			if err := w.commitBatch(ctx, batch); err != nil {
				slog.WarnContext(ctx, "mirror batch failed", "err", err)
				break
			}
			batch = w.newCopyBatch(ctx)
		}
	}
	for len(running) > 0 {
		wait()
	}
	if err := w.commitBatch(ctx, batch); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "mirror batch failed", "err", err)
	}
}

// copyTarget is what two copies running at once must not share.
type copyTarget struct {
	destination, generation, source, file int64
	key, path                             string
}

func (w Worker) target(ctx context.Context, job *Job) (copyTarget, error) {
	t := copyTarget{destination: job.DestinationID, generation: job.GenerationID, key: job.ObjectKey}
	err := w.Queue.DB.QueryRow(ctx, "SELECT COALESCE(source_storage_id,0), source_path, source_file_id FROM slm_generations WHERE id=?", job.GenerationID).
		Scan(&t.source, &t.path, &t.file)
	return t, err
}

func overlaps(running map[*Job]copyTarget, t copyTarget) bool {
	for _, o := range running {
		if o.destination == t.destination && o.key == t.key || o.generation == t.generation ||
			o.source == t.source && o.path == t.path || t.file != 0 && o.file == t.file {
			return true
		}
	}
	return false
}

func (w Worker) objectStore(ctx context.Context, id int64) bool {
	b, err := w.Files.Backend(ctx, id)
	if err != nil {
		return false // the job runs alone and records the error
	}
	_, local := files.Raw(b).(*storage.Local)
	return !local
}

// CleanupAbandoned aborts multipart uploads owned by terminal, old jobs.
func (w Worker) CleanupAbandoned(ctx context.Context, older time.Duration) error {
	cutoff := time.Now().Add(-older).Unix()
	rows, err := w.Queue.DB.Query(ctx, `SELECT u.job_id, j.destination_id, j.object_key, u.upload_id, j.generation_id, j.action, COALESCE(j.destination_prefix,'')
		FROM slm_job_uploads u JOIN slm_jobs j ON j.id = u.job_id
		WHERE j.state IN (?, ?) AND u.created_at < ?`, StateDone, StateFailed, cutoff)
	if err != nil {
		return err
	}
	type abandoned struct {
		jobID, destinationID int64
		objectKey, uploadID  string
	}
	var jobs []abandoned
	for rows.Next() {
		var a abandoned
		var generation int64
		var action, prefix string
		if err := rows.Scan(&a.jobID, &a.destinationID, &a.objectKey, &a.uploadID, &generation, &action, &prefix); err != nil {
			rows.Close()
			return err
		}
		if (action == "copy" || action == "tier") && !flatKey(a.objectKey, prefix, generation) {
			a.objectKey = stagingKey(prefix, a.jobID)
		}
		jobs = append(jobs, a)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var errs []error
	for _, a := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := func() error {
			b, err := w.Files.Backend(ctx, a.destinationID)
			if err != nil {
				return err
			}
			if multipart, ok := files.Raw(b).(storage.Multipart); ok {
				if err := multipart.AbortMultipart(ctx, a.objectKey, a.uploadID); err != nil {
					return err
				}
			}
			return w.Queue.DeleteUpload(ctx, a.jobID)
		}(); err != nil {
			errs = keepError(errs, fmt.Errorf("SLM job %d: %w", a.jobID, err))
		}
	}
	return errors.Join(errs...)
}

// RunOnce runs one ready job and commits it before it returns.
func (w Worker) RunOnce(ctx context.Context, owner string) (bool, error) {
	if err := w.Queue.RepairQuarantined(ctx); err != nil {
		return false, err
	}
	w.claims = &claimCache{}
	batch := w.newCopyBatch(ctx)
	h, err := w.next(ctx, owner, batch)
	if err != nil || h == nil {
		return false, err
	}
	err = w.run(ctx, h, batch)
	if cerr := w.commitBatch(ctx, batch); err == nil {
		err = cerr
	}
	return true, err
}

// held is a claimed job whose lease is renewed until release.
type held struct {
	job *Job
	// ctx is cancelled with errLeaseLost when the job is no longer ours. It carries the fsync batch of local copies.
	ctx     context.Context
	release func()
}

var errLeaseLost = errors.New("SLM job lease lost")

func (w Worker) lease() time.Duration {
	if w.Lease <= 0 {
		return 10 * time.Minute
	}
	return w.Lease
}

// next claims one ready job, or returns nil.
func (w Worker) next(ctx context.Context, owner string, batch *copyBatch) (*held, error) {
	lease := w.lease()
	job, err := w.Queue.claim(ctx, w.claims, owner, lease)
	if err != nil || job == nil {
		return nil, err
	}
	hctx, cancel := context.WithCancelCause(batch.ctx)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(max(lease/3, time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-hctx.Done():
				return
			case <-t.C:
			}
			ours, err := w.Queue.renew(hctx, job, lease)
			if err != nil {
				slog.WarnContext(hctx, "mirror job lease not renewed", "job_id", job.ID, "err", err)
			} else if !ours {
				cancel(errLeaseLost)
				return
			}
		}
	}()
	// release waits for the renewal to end, so that none runs beside Complete or Fail. It may be called twice.
	return &held{job: job, ctx: hctx, release: sync.OnceFunc(func() { close(stop); <-done; cancel(nil) })}, nil
}

// lost reports, and logs, that another owner took the job: there is nothing to record for it.
func lost(ctx context.Context, job *Job) bool {
	if !errors.Is(context.Cause(ctx), errLeaseLost) {
		return false
	}
	slog.WarnContext(ctx, "mirror job lease lost; its work is dropped", "job_id", job.ID)
	return true
}

func retryAt(job *Job) time.Time { return time.Now().Add(time.Minute << min(job.Attempts-1, 6)) }

// run does a claimed job. Copies to local storages are staged into batch and committed later; the rest finishes here.
func (w Worker) run(ctx context.Context, h *held, batch *copyBatch) error {
	job := h.job
	ctx, span := otel.Tracer("ncclone/slm").Start(ctx, "slm.job", trace.WithAttributes(attribute.String("slm.action", job.Action)))
	defer span.End()
	if job.Action == "copy" || job.Action == "tier" {
		if !w.objectStore(ctx, job.DestinationID) {
			return w.stage(ctx, h, batch)
		}
		// An upload takes long and needs no fsync: record it as soon as it is verified.
		one := w.newCopyBatch(ctx)
		err := w.stage(ctx, h, one)
		if cerr := w.commitBatch(ctx, one); err == nil {
			err = cerr
		}
		return err
	}
	defer h.release()
	switch job.Action {
	case "delete", "break", "trash-purge", "trash-move":
	default:
		err := fmt.Errorf("unsupported SLM action %q", job.Action)
		slmJobs.Add(ctx, 1, metric.WithAttributes(attribute.String("action", job.Action), attribute.String("result", "failed")))
		h.release()
		return w.failJob(ctx, job, retryAt(job), err)
	}
	var err error
	switch job.Action {
	case "trash-move":
		err = w.trashMove(trace.ContextWithSpan(h.ctx, span), job)
	default:
		err = w.delete(trace.ContextWithSpan(h.ctx, span), job)
	}
	h.release()
	if err != nil {
		if lost(h.ctx, job) {
			return nil
		}
		if failErr := w.failJob(ctx, job, retryAt(job), err); failErr != nil {
			return errors.Join(err, failErr)
		}
		return err
	}
	if err := w.Queue.Complete(ctx, job); err != nil {
		return err
	}
	if job.Action == "break" {
		return nil
	}
	if job.Action == "delete" {
		return FinishMirrorDeletion(ctx, w.Queue.DB, job.PolicyID)
	}
	return nil
}

func (w Worker) delete(ctx context.Context, job *Job) error {
	b, err := w.Files.Backend(ctx, job.DestinationID)
	if err != nil {
		return err
	}
	// trash-purge removes replicas of already-deleted source files; keepLastCopy would wrongly block it.
	if job.Action != "trash-purge" {
		if err := w.keepLastCopy(ctx, b, job); err != nil {
			return err
		}
	}
	if err := b.Remove(ctx, job.ObjectKey); err != nil {
		return err
	}
	_, err = w.Queue.DB.Exec(ctx, `DELETE FROM slm_copies WHERE storage_id = ? AND object_key = ?`, job.DestinationID, job.ObjectKey)
	return err
}

// trashMove moves replica c to .trash/ on its destination. Called by the trash-move job handler.
// The object key in the job is the current location; the destination path (.trash/...)
// is stored in checkpoint. It holds moveMu like delete because it renames an object.
func (w Worker) trashMove(ctx context.Context, job *Job) error {
	dst, err := w.Files.Backend(ctx, job.DestinationID)
	if err != nil {
		return err
	}
	moveMu.Lock()
	defer moveMu.Unlock()
	record := func(tx *db.Tx) error {
		if err := repoint(ctx, tx, mirrored{generation: job.GenerationID, dst: job.DestinationID, key: job.ObjectKey}, job.Checkpoint); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE slm_copies SET deleted_at=? WHERE generation_id=? AND storage_id=? AND object_key=? AND role='replica'",
			time.Now().Unix(), job.GenerationID, job.DestinationID, job.Checkpoint)
		return err
	}
	present, err := exists(ctx, dst, job.ObjectKey)
	if err != nil {
		return err
	}
	if !present {
		return w.settleMissing(ctx, dst, job, record)
	}
	return moveObject(ctx, w.Queue.DB, dst, job.ObjectKey, job.Checkpoint, record)
}

// settleMissing records a trash move whose object is not at its old name. A record left as it is makes the
// follower queue the same move again on every pass.
func (w Worker) settleMissing(ctx context.Context, dst storage.Backend, job *Job, record func(*db.Tx) error) error {
	c := mirrored{generation: job.GenerationID, dst: job.DestinationID, key: job.ObjectKey}
	err := w.Queue.DB.QueryRow(ctx, "SELECT id FROM slm_copies WHERE generation_id=? AND storage_id=? AND object_key=? AND role='replica'",
		c.generation, c.dst, c.key).Scan(&c.id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // an earlier run moved and recorded it
	}
	if err != nil {
		return err
	}
	moved, err := exists(ctx, dst, job.Checkpoint)
	if err != nil {
		return err
	}
	if moved {
		return w.Queue.DB.InTx(ctx, record)
	}
	// An unmounted disk or a wrong bucket looks as if every object was gone.
	list, err := dst.List(ctx, "")
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(list, func(i storage.Info) bool { return i.Name != storage.Internal }) {
		return errors.New("mirror destination is empty: keeping the record of a copy that is not there")
	}
	slog.WarnContext(ctx, "mirror copy of a deleted file is gone: its record is dropped", "destination_storage", c.dst, "object", c.key)
	return w.Queue.DB.InTx(ctx, func(tx *db.Tx) error { return forget(ctx, tx, c) })
}

// keepLastCopy returns an error, which delays the job, when its replica may be the last good copy of a file.
func (w Worker) keepLastCopy(ctx context.Context, dst storage.Backend, job *Job) error {
	if _, err := dst.Stat(ctx, job.ObjectKey); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var sid, file int64
	var name string
	var other bool
	// A replica with its own delete still open does not count: the two jobs would each rely on the other.
	err := w.Queue.DB.QueryRow(ctx, `SELECT COALESCE(g.source_storage_id,0), g.source_path, g.source_file_id,
		EXISTS(SELECT 1 FROM slm_copies o WHERE o.generation_id=c.generation_id AND o.role='replica' AND o.state='verified' AND o.deleted_at=0
			AND NOT EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id=o.generation_id AND j.destination_id=o.storage_id
				AND j.object_key=o.object_key AND j.action IN ('break','delete') AND j.state<>'done'))
		FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.storage_id=? AND c.object_key=? AND c.generation_id=? AND c.deleted_at=0`,
		job.DestinationID, job.ObjectKey, job.GenerationID).Scan(&sid, &name, &file, &other)
	if errors.Is(err, sql.ErrNoRows) || err == nil && other {
		return nil
	} else if err != nil {
		return err
	}
	// The file ID follows renames and the trash, which the generation's path may not have caught up with.
	if file != 0 {
		err := w.Queue.DB.QueryRow(ctx, "SELECT storage_id, path FROM filecache WHERE id=?", file).Scan(&sid, &name)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	// Only a removed home, which has a root, is gone for good. An unmounted bucket that lost its keys was never checked.
	// Homes write the key as "root", mounts as "Root", and LIKE is case-sensitive on PostgreSQL.
	var removed bool
	if err := w.Queue.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM storages WHERE id=? AND kind='removed' AND LOWER(config) LIKE '%"root":%')`, sid).Scan(&removed); err != nil {
		return err
	}
	if sid == 0 || removed {
		return nil
	}
	src, err := w.Files.Backend(ctx, sid)
	if err == nil {
		if _, err = src.Stat(ctx, name); err == nil {
			return nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("kept: the original %q is missing, so this copy is the last one; restore the file from it, or delete the copy by hand", name)
		}
	}
	// %v, not %w: failJob ends a job for good on ErrEmptyStorage, and an unreachable source can come back.
	return fmt.Errorf("copy not deleted, the original %q cannot be checked: %v", name, err)
}

// SupersededMessage is the stored error of a job dropped because its source changed or was deleted.
const SupersededMessage = "source superseded"

var errSuperseded = errors.New(SupersededMessage)

// TierStoppedMessage is the stored error of a tier job ended because its policy stopped. It is not a failure.
const TierStoppedMessage = "tier policy paused, changed or deleted"

var errTierStopped = errors.New(TierStoppedMessage)

// copyBatchSize is how many staged copies share one fsync flush.
const copyBatchSize = 64

// copyBatch holds copies written with deferred fsync until commitBatch flushes them.
type copyBatch struct {
	ctx   context.Context
	sync  *storage.SyncBatch
	items []batchItem
}

type batchItem struct {
	*held
	st copyState
}

// copyState is a copy that is written and verified, waiting for its commit.
type copyState struct {
	sourceStorage int64
	sourcePath    string
	expectedHash  string
	tag           string
	expectedSize  int64
	dst           storage.Backend
	written       string // where the checked bytes are; differs from the job's key until publish renames them
	prefix        string
	sums          digests // of the source, unset for a reused file
	proven        bool    // the staged object's ETag proved its content, so ETags mean something on this store
	readBack      bool    // false: only the store's ETag proved the content
	// reused is set when written is a file that already lay at the job's key: it is not ours to remove.
	reused *storage.Info
}

func (w Worker) newCopyBatch(ctx context.Context) *copyBatch {
	bctx, sb := storage.WithSyncBatch(ctx)
	return &copyBatch{ctx: bctx, sync: sb}
}

// stage writes a copy with its fsync deferred into batch. commitBatch records it once the batch is flushed.
func (w Worker) stage(ctx context.Context, h *held, batch *copyBatch) error {
	job := h.job
	// The job may have waited for others: a copy whose policy was paused meanwhile does not start.
	if job.Action == "copy" && job.PolicyID != 0 {
		var wanted bool
		err := w.Queue.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1`+mirrorTarget+`
			WHERE j.id=? AND p.enabled AND `+currentTarget+`)`, job.ID).Scan(&wanted)
		if err == nil && !wanted {
			h.release()
			return w.Queue.updateClaim(ctx, job, StatePending, "")
		}
		// An error is left to the copy and its commit, which checks again.
	}
	if job.Action == "tier" && job.PolicyID != 0 {
		var wanted bool
		err := w.Queue.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM slm_policies p WHERE p.id=? AND p.revision=? AND "+liveTier+")", job.PolicyID, job.PolicyRevision).Scan(&wanted)
		if err == nil && !wanted {
			h.release()
			return w.Queue.updateClaim(ctx, job, StatePending, "")
		}
	}
	st, err := w.copyStage(h.ctx, job)
	if err != nil {
		h.release()
		if lost(h.ctx, job) {
			return nil
		}
		return w.failCopy(ctx, job, err)
	}
	batch.items = append(batch.items, batchItem{held: h, st: st})
	return nil
}

// commitBatch fsyncs every staged file, then records each job as verified and done. A flush error fails every staged job.
func (w Worker) commitBatch(ctx context.Context, batch *copyBatch) error {
	flushErr := batch.sync.Flush()
	var first error
	for _, it := range batch.items {
		err := flushErr
		if err == nil {
			err = w.commit(it.ctx, it.job, it.st)
		}
		it.release()
		if err == nil {
			slmJobs.Add(ctx, 1, metric.WithAttributes(attribute.String("action", it.job.Action), attribute.String("result", "done")))
			if err = w.Queue.Complete(ctx, it.job); err != nil {
				first = errors.Join(first, err)
			}
			continue
		}
		if lost(it.ctx, it.job) {
			continue
		}
		if err = w.failCopy(ctx, it.job, err); err != nil {
			first = errors.Join(first, err)
		}
	}
	batch.items = nil
	return first
}

// failCopy records a failed copy. A superseded source ends the job without a retry.
func (w Worker) failCopy(ctx context.Context, job *Job, err error) error {
	if errors.Is(err, errSuperseded) || errors.Is(err, errTierStopped) {
		return w.Queue.updateClaim(ctx, job, StateFailed, err.Error())
	}
	slmJobs.Add(ctx, 1, metric.WithAttributes(attribute.String("action", job.Action), attribute.String("result", "failed")))
	if failErr := w.failJob(ctx, job, retryAt(job), err); failErr != nil {
		return errors.Join(err, failErr)
	}
	return err
}

func (w Worker) failJob(ctx context.Context, job *Job, retry time.Time, err error) error {
	if errors.Is(err, files.ErrEmptyStorage) {
		return w.Queue.updateClaim(ctx, job, StateFailed, err.Error())
	}
	return w.Queue.Fail(ctx, job, retry, err.Error())
}

// copyStage writes the job's object and verifies it, by the store's ETag or by reading it back. It does not fsync or
// record the copy.
func (w Worker) copyStage(ctx context.Context, job *Job) (copyState, error) {
	var sourceStorage int64
	var sourcePath, expectedHash, tag string
	var expectedSize int64
	if err := w.Queue.DB.QueryRow(ctx, `SELECT COALESCE(source_storage_id, 0), source_path, size, sha256,source_etag FROM slm_generations WHERE id = ?`, job.GenerationID).
		Scan(&sourceStorage, &sourcePath, &expectedSize, &expectedHash, &tag); err != nil {
		return copyState{}, err
	}
	if job.ObjectKey == "" {
		return copyState{}, fmt.Errorf("SLM job %d has no destination", job.ID)
	}
	var src io.ReadSeekCloser
	var err error
	var uploaded string // hash recorded when the primary was saved
	if tag != "" {
		var current string
		err = w.Queue.DB.QueryRow(ctx, "SELECT etag,sha256 FROM filecache WHERE storage_id=? AND path=?", sourceStorage, sourcePath).Scan(&current, &uploaded)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current != tag {
			err = errSuperseded
		} else if err != nil {
			return copyState{}, err
		}
	}
	if err == nil {
		if sourceStorage == 0 || sourcePath == "" {
			err = fs.ErrNotExist
		} else {
			var removed bool
			if err := w.Queue.DB.QueryRow(ctx, "SELECT kind='removed' FROM storages WHERE id=?", sourceStorage).Scan(&removed); err != nil {
				return copyState{}, err
			}
			if removed {
				err = errSuperseded // its keys are gone, so a retry cannot help
			} else {
				backend, openErr := w.Files.Backend(ctx, sourceStorage)
				err = openErr
				if err == nil {
					src, err = backend.Open(ctx, sourcePath)
				}
			}
		}
	}
	if err != nil {
		if expectedHash == "" {
			return copyState{}, err
		}
		src, err = w.replicaSource(ctx, job, expectedSize, expectedHash, err)
		if err != nil {
			return copyState{}, err
		}
		tag = "" // The replica is bound to the generation even if the primary has changed.
	} else if expectedHash == "" {
		// A primary that no longer matches its upload fails verification instead of being replicated.
		expectedHash = uploaded
	}
	defer src.Close()
	dst, err := w.Files.Backend(ctx, job.DestinationID)
	if err != nil {
		return copyState{}, err
	}
	written, prefix := job.ObjectKey, ""
	if job.Action == "copy" || job.Action == "tier" {
		if err := w.Queue.DB.QueryRow(ctx, "SELECT COALESCE(destination_prefix,'') FROM slm_jobs WHERE id=?", job.ID).Scan(&prefix); err != nil {
			return copyState{}, err
		}
		if !flatKey(job.ObjectKey, prefix, job.GenerationID) {
			if job.Action == "copy" {
				seen, digest, readBack, err := w.reusable(ctx, job, dst, src, expectedSize, expectedHash)
				if err != nil {
					return copyState{}, err
				}
				if seen != nil {
					return copyState{sourceStorage: sourceStorage, sourcePath: sourcePath, expectedHash: digest, tag: tag, expectedSize: expectedSize, dst: dst, written: written, prefix: prefix, readBack: readBack, reused: seen}, nil
				}
			}
			written = stagingKey(prefix, job.ID)
		}
	}
	if err := mkdirParents(ctx, dst, written); err != nil {
		return copyState{}, err
	}
	var sums digests
	var info storage.Info
	raw := files.Raw(dst) // the tier view has no multipart upload, and answers for moved files with other objects
	if multipart, ok := raw.(storage.Multipart); ok && expectedSize >= multipartPartSize {
		if sums, err = w.copyMultipart(ctx, job, written, src, multipart, expectedSize); err != nil {
			return copyState{}, err
		}
		// An error must not pass for an ETag that proves nothing: the final copy would then be checked by size only.
		if info, err = raw.Stat(ctx, written); err != nil {
			return copyState{}, err
		}
	} else {
		hash, sum := sha256.New(), md5.New()
		if info, err = dst.Write(ctx, written, countingReader{ctx, io.TeeReader(src, io.MultiWriter(hash, sum)), job.Action}, expectedSize, time.Time{}); err != nil {
			return copyState{}, err
		}
		sums = digests{sha256: hex.EncodeToString(hash.Sum(nil)), md5: hex.EncodeToString(sum.Sum(nil))}
	}
	if expectedHash == "" {
		expectedHash = sums.sha256
	} else if sums.sha256 != expectedHash {
		// The ETag only says that the store has what was sent; the source itself must still be the recorded content.
		return copyState{}, fmt.Errorf("SLM copy verification failed: source sha256 %s/%s", sums.sha256, expectedHash)
	}
	proven := etagProves(info, expectedSize, sums)
	// Only a mirror copy is left unread. Any other job may be followed by the deletion of the original.
	readBack := !proven || job.Action != "copy"
	if readBack {
		if err := verify(ctx, raw, written, expectedSize, expectedHash); err != nil {
			return copyState{}, err
		}
	}
	return copyState{sourceStorage: sourceStorage, sourcePath: sourcePath, expectedHash: expectedHash, tag: tag, expectedSize: expectedSize, dst: dst, written: written, prefix: prefix, sums: sums, proven: proven, readBack: readBack}, nil
}

// digests are the hashes of source bytes. parts is the ETag a store gives them as a multipart object of
// partSizeFor parts, "" when they are not uploaded that way.
type digests struct{ sha256, md5, parts string }

// partsETag is the ETag of a multipart object whose parts have the MD5 sums in sums.
func partsETag(sums []byte) string {
	return fmt.Sprintf("%x-%d", md5.Sum(sums), len(sums)/md5.Size)
}

// readDigests hashes all of src, which should hold size bytes, and returns how many it held.
func readDigests(src io.Reader, size int64) (digests, int64, error) {
	full, sum := sha256.New(), md5.New()
	var sums []byte
	var total int64
	for {
		part := md5.New()
		n, err := io.CopyN(io.MultiWriter(full, sum, part), src, partSizeFor(size))
		total += n
		if n > 0 {
			sums = part.Sum(sums)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return digests{}, total, err
		}
	}
	d := digests{sha256: hex.EncodeToString(full.Sum(nil)), md5: hex.EncodeToString(sum.Sum(nil))}
	if size >= multipartPartSize {
		d.parts = partsETag(sums)
	}
	return d, total, nil
}

// etagProves reports whether the store's ETag shows that the object holds the content with these digests. False
// means unknown, not different: with KMS or customer keys an ETag can look like an MD5 and not be one.
func etagProves(info storage.Info, size int64, d digests) bool {
	return !info.IsDir && info.Size == size && info.ETag != "" && (info.ETag == d.md5 || info.ETag == d.parts)
}

// reusable looks for a file at the job's key that no copy records and that holds exactly the content to be copied.
// It returns nil when the normal copy has to run. digest may be empty. src is read and rewound; readBack is false when
// the existing file was not read.
func (w Worker) reusable(ctx context.Context, job *Job, dst storage.Backend, src io.ReadSeeker, size int64, digest string) (seen *storage.Info, sha string, readBack bool, err error) {
	var taken bool
	if err := w.Queue.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_copies WHERE storage_id=? AND object_key=?)
		OR EXISTS(SELECT 1 FROM slm_job_uploads WHERE job_id=?)`, job.DestinationID, job.ObjectKey, job.ID).Scan(&taken); err != nil || taken {
		return nil, "", false, err
	}
	// An existing file that cannot be read is no reason to fail: a real outage fails the copy that follows.
	// Raw: the tier view would answer for a moved file with bytes that are not at this name.
	dst = files.Raw(dst)
	info, err := dst.Stat(ctx, job.ObjectKey)
	if err != nil || info.IsDir || info.Size != size {
		return nil, "", false, nil
	}
	have, n, readErr := readDigests(src, size)
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, "", false, err
	}
	if digest == "" {
		if readErr != nil || n != size {
			return nil, "", false, readErr
		}
		digest = have.sha256
	}
	// A source that is damaged or unreadable says nothing about the existing file, which may be the good one.
	if have.sha256 == digest && etagProves(info, size, have) {
		return &info, digest, false, nil
	}
	if verify(ctx, dst, job.ObjectKey, size, digest) != nil {
		return nil, "", false, nil
	}
	return &info, digest, true, nil
}

// adopt records a reused file. It was compared without moveMu, so it must still be there, unchanged, under the job's
// key and unrecorded; otherwise the retried job starts over. It only reads the object, so it shares moveMu unless the
// name is taken.
func adopt(ctx context.Context, d *db.DB, job *Job, st copyState, check func(*db.Tx, bool) error, record func(*db.Tx, string) error) error {
	moveMu.RLock()
	if release, ok := reserve(st.written); ok {
		defer moveMu.RUnlock()
		defer release()
	} else {
		moveMu.RUnlock()
		moveMu.Lock()
		defer moveMu.Unlock()
	}
	now, err := files.Raw(st.dst).Stat(ctx, st.written)
	if err != nil {
		return err
	}
	if now.IsDir || now.Size != st.reused.Size || !now.MTime.Equal(st.reused.MTime) || now.ETag != st.reused.ETag {
		return fmt.Errorf("the existing file %q changed while it was compared", st.written)
	}
	return d.InTx(ctx, func(tx *db.Tx) error {
		if err := check(tx, true); err != nil {
			return err
		}
		var key string
		var recorded bool
		if err := tx.QueryRow(ctx, `SELECT object_key, EXISTS(SELECT 1 FROM slm_copies WHERE storage_id=? AND object_key=?)
			FROM slm_jobs WHERE id=?`, job.DestinationID, st.written, job.ID).Scan(&key, &recorded); err != nil {
			return err
		}
		if key != st.written || recorded {
			return fmt.Errorf("the destination name %q changed while the existing file was compared", st.written)
		}
		return record(tx, key)
	})
}

// commit records a staged copy as verified in the database. Its file must already be flushed.
func (w Worker) commit(ctx context.Context, job *Job, st copyState) error {
	sourceStorage, sourcePath, expectedHash, tag := st.sourceStorage, st.sourcePath, st.expectedHash, st.tag
	final := job.ObjectKey
	// check validates the job and, with source, that its file has not changed since it was read.
	check := func(tx *db.Tx, source bool) error {
		source = source && tag != ""
		if source {
			if err := tx.Lock(ctx, sourceStorage); err != nil {
				return err
			}
		}
		var valid bool
		if err := tx.QueryRow(ctx, `UPDATE slm_jobs SET fence=fence WHERE id=? AND state='running' AND fence=? AND lease_owner=? RETURNING TRUE`, job.ID, job.Fence, job.LeaseOwner).Scan(&valid); errors.Is(err, sql.ErrNoRows) {
			return ErrStaleJob
		} else if err != nil {
			return err
		}
		if source {
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM filecache WHERE storage_id=? AND path=? AND etag=?)", sourceStorage, sourcePath, tag).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return errSuperseded
			}
		}
		if job.PolicyID != 0 && job.Action == "tier" {
			var draining bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_tier_drains WHERE policy_id=? AND source_storage_id=? AND state='running')`, job.PolicyID, job.DestinationID).Scan(&draining); err != nil {
				return err
			}
			if draining {
				return ErrStaleJob
			}
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM slm_policies p WHERE p.id=? AND p.revision=? AND "+liveTier+")", job.PolicyID, job.PolicyRevision).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return errTierStopped
			}
		}
		if job.PolicyID != 0 && job.Action == "copy" {
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1`+mirrorTarget+`
				WHERE j.id=? AND p.enabled AND `+currentTarget+`)`, job.ID).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return ErrStaleJob
			}
		}
		return tx.QueryRow(ctx, "SELECT TRUE FROM slm_generations WHERE id=? AND (sha256='' OR sha256=?) AND state<>'retired'", job.GenerationID, expectedHash).Scan(&valid)
	}
	record := func(tx *db.Tx, key string) error {
		final = key
		// The first verified writer fixes the hash for every destination.
		var revision int64
		if err := tx.QueryRow(ctx, `UPDATE slm_generations SET sha256=?,manifest_revision=manifest_revision+1
			WHERE id=? AND (sha256='' OR sha256=?) AND state<>'retired' RETURNING manifest_revision`,
			expectedHash, job.GenerationID, expectedHash).Scan(&revision); err != nil {
			return err
		}
		method := "etag-md5"
		if st.readBack {
			method = "sha256-readback"
		}
		var copyID int64
		if err := tx.QueryRow(ctx, `INSERT INTO slm_copies
			(generation_id, storage_id, object_key, object_version, role, state, verified_at, method, checked_at)
			VALUES (?, ?, ?, ?, ?, 'verified', ?, ?, ?)
			ON CONFLICT (storage_id, object_key, object_version) DO UPDATE SET state = excluded.state, verified_at = excluded.verified_at, method = excluded.method, checked_at = excluded.checked_at
			RETURNING id`, job.GenerationID, job.DestinationID, final, "", copyRole(job), time.Now().Unix(), method, time.Now().Unix()).Scan(&copyID); err != nil {
			return err
		}
		if job.PolicyID != 0 && job.Action == "tier" {
			if err := recordTiered(ctx, tx, copyID, sourceStorage, sourcePath, tag); err != nil {
				return err
			}
		}
		payload, err := json.Marshal(map[string]any{"copy_id": copyID, "generation_id": job.GenerationID, "storage_id": job.DestinationID, "object_key": final, "state": "verified"})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO slm_manifest_events (generation_id, revision, payload, published_at) VALUES (?, ?, ?, ?) ON CONFLICT (generation_id, revision) DO NOTHING`, job.GenerationID, revision, string(payload), time.Now().Unix())
		return err
	}
	// checkFinal checks the object that an object store made at final by copying the staged one.
	checkFinal := func(final string) error {
		dst := files.Raw(st.dst)
		info, err := dst.Stat(ctx, final)
		if err != nil {
			return err
		}
		if info.IsDir || info.Size != st.expectedSize {
			return fmt.Errorf("SLM copy verification failed: %q has size %d/%d", final, info.Size, st.expectedSize)
		}
		// Where the staged object's ETag proved nothing, the store's ETags mean nothing: the size must do.
		if etagProves(info, st.expectedSize, st.sums) || !st.proven {
			return nil
		}
		st.readBack = true
		return verify(ctx, dst, final, st.expectedSize, st.expectedHash)
	}
	var err error
	if st.reused != nil {
		err = adopt(ctx, w.Queue.DB, job, st, check, record)
	} else if st.written != job.ObjectKey {
		err = publish(ctx, w.Queue.DB, job, st.dst, st.written, st.prefix, check, record, checkFinal)
	} else {
		err = w.Queue.DB.InTx(ctx, func(tx *db.Tx) error {
			if err := check(tx, true); err != nil {
				return err
			}
			return record(tx, final)
		})
	}
	// A staged copy of a tree key is never published; removing it cannot touch a verified copy.
	// The staged object is named after the job: once another owner claimed it, the object is theirs.
	if st.reused == nil && (errors.Is(err, errSuperseded) || errors.Is(err, errTierStopped) || errors.Is(err, ErrStaleJob) && st.written != job.ObjectKey) && !takenOver(ctx, w.Queue.DB, job) {
		if cleanupErr := st.dst.Remove(ctx, st.written); cleanupErr != nil {
			return cleanupErr
		}
	}
	if err != nil {
		return err
	}
	job.ObjectKey = final
	if st.reused == nil {
		return nil
	}
	// A run that stopped between placing its copy and recording it can leave its staged object on an object store.
	staging := stagingKey(st.prefix, job.ID)
	left, err := exists(ctx, st.dst, staging)
	if err == nil && left {
		err = st.dst.Remove(ctx, staging)
	}
	if err != nil {
		slog.WarnContext(ctx, "mirror staged object left", "object", staging, "err", err)
	}
	return nil
}

func (w Worker) replicaSource(ctx context.Context, job *Job, size int64, digest string, sourceErr error) (io.ReadSeekCloser, error) {
	rows, err := w.Queue.DB.Query(ctx, `SELECT c.storage_id,c.object_key FROM slm_copies c
 LEFT JOIN slm_policy_destinations d ON d.storage_id=c.storage_id AND d.policy_id=?
 WHERE c.generation_id=? AND c.storage_id<>? AND c.role='replica' AND c.state='verified' AND c.deleted_at=0
 AND (?=0 OR EXISTS(SELECT 1 FROM slm_jobs j WHERE j.policy_id=d.policy_id AND j.generation_id=c.generation_id
 AND j.destination_id=d.storage_id AND j.destination_prefix=d.prefix AND j.object_key=c.object_key AND j.action='copy'))
 ORDER BY d.priority,c.id`, job.PolicyID, job.GenerationID, job.DestinationID, job.PolicyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var key string
		if err := rows.Scan(&id, &key); err != nil {
			return nil, err
		}
		b, err := w.Files.Backend(ctx, id)
		if err != nil {
			continue
		}
		f, err := b.Open(ctx, key)
		if err != nil {
			continue
		}
		if err = verifyBytes(f, size, digest); err == nil {
			if _, err = f.Seek(0, io.SeekStart); err == nil {
				return f, nil
			}
		}
		f.Close()
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, sourceErr
}

// multipartPartSize is the smallest part, and maxMultipartParts the most parts S3 accepts for one object.
const (
	multipartPartSize int64 = 16 << 20
	maxMultipartParts       = 10_000
)

// partSizeFor is the part size of an object of size bytes: larger parts only where the smallest would be too many.
// shortcut: each upload slot holds a whole part in memory (105 MiB for a 1 TiB file), stream them if that is too much.
func partSizeFor(size int64) int64 {
	return max(multipartPartSize, ((size-1)/maxMultipartParts>>20+1)<<20)
}

func (w Worker) copyMultipart(ctx context.Context, job *Job, key string, src io.ReadSeeker, dst storage.Multipart, size int64) (digests, error) {
	upload, err := w.Queue.Upload(ctx, job.ID)
	if err == nil && upload.PartSize*maxMultipartParts < size { // begun by an older version: it can never be completed
		if err := dst.AbortMultipart(ctx, key, upload.UploadID); err != nil {
			return digests{}, err
		}
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		// Older versions dropped an upload's row and left its parts: they must not count for this one.
		if err := w.Queue.DeleteUpload(ctx, job.ID); err != nil {
			return digests{}, err
		}
		uploadID, beginErr := dst.BeginMultipart(ctx, key)
		if beginErr != nil {
			return digests{}, beginErr
		}
		upload = Upload{UploadID: uploadID, PartSize: partSizeFor(size)}
		if err := w.Queue.SaveUpload(ctx, job.ID, upload); err != nil {
			return digests{}, err
		}
	} else if err != nil {
		return digests{}, err
	}
	parts, err := w.Queue.Parts(ctx, job.ID)
	if err != nil {
		return digests{}, err
	}
	var complete []storage.MultipartPart
	fullHash, fullMD5 := sha256.New(), md5.New()
	var partSums []byte
	for number, offset := 1, int64(0); offset < size; number, offset = number+1, offset+upload.PartSize {
		partSize := upload.PartSize
		if remaining := size - offset; remaining < partSize {
			partSize = remaining
		}
		if _, err := src.Seek(offset, io.SeekStart); err != nil {
			return digests{}, err
		}
		data, err := io.ReadAll(io.LimitReader(src, partSize))
		if err != nil || int64(len(data)) != partSize {
			return digests{}, errors.Join(err, io.ErrUnexpectedEOF)
		}
		digest := sha256.Sum256(data)
		hexDigest := hex.EncodeToString(digest[:])
		fullHash.Write(data)
		fullMD5.Write(data)
		partSum := md5.Sum(data)
		partSums = append(partSums, partSum[:]...)
		part, exists := parts[number]
		if !exists || part.Offset != offset || part.Size != partSize || part.SHA256 != hexDigest {
			sent := bytes.NewReader(data)
			etag, err := dst.UploadPart(ctx, key, upload.UploadID, number, countingPart{countingReader{ctx, sent, job.Action}, sent}, partSize, hexDigest)
			if err != nil {
				return digests{}, w.forgetGoneUpload(ctx, job.ID, err)
			}
			part = Part{Number: number, Offset: offset, Size: partSize, ETag: etag, SHA256: hexDigest}
			if err := w.Queue.SavePart(ctx, job.ID, part); err != nil {
				return digests{}, err
			}
		}
		complete = append(complete, storage.MultipartPart{Number: number, ETag: part.ETag})
	}
	if err := dst.CompleteMultipart(ctx, key, upload.UploadID, complete); err != nil {
		return digests{}, w.forgetGoneUpload(ctx, job.ID, err)
	}
	// A completed upload ID cannot be resumed on a later repair or verification retry.
	sums := digests{sha256: hex.EncodeToString(fullHash.Sum(nil)), md5: hex.EncodeToString(fullMD5.Sum(nil)), parts: partsETag(partSums)}
	return sums, w.Queue.DeleteUpload(ctx, job.ID)
}

// forgetGoneUpload drops the saved state of an upload the store no longer knows, so that the retry starts a new one.
func (w Worker) forgetGoneUpload(ctx context.Context, jobID int64, err error) error {
	if errors.Is(err, storage.ErrUploadGone) {
		return errors.Join(err, w.Queue.DeleteUpload(ctx, jobID))
	}
	return err
}

func verify(ctx context.Context, b interface {
	Open(context.Context, string) (io.ReadSeekCloser, error)
}, p string, size int64, expected string) error {
	f, err := b.Open(ctx, p)
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyBytes(f, size, expected)
}

func verifyBytes(f io.Reader, size int64, expected string) error {
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if n != size || got != expected {
		return fmt.Errorf("SLM copy verification failed: size %d/%d, sha256 %s/%s", n, size, got, expected)
	}
	return nil
}
