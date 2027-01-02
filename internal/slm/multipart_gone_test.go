package slm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"kaliumstorage/internal/storage"
)

// forgetfulS3 knows only the uploads it started itself.
type forgetfulS3 struct {
	started int
	uploads map[string]map[int]bool
}

func (m *forgetfulS3) BeginMultipart(context.Context, string) (string, error) {
	m.started++
	id := fmt.Sprint("u", m.started)
	m.uploads[id] = map[int]bool{}
	return id, nil
}

func (m *forgetfulS3) UploadPart(_ context.Context, _, id string, n int, _ io.Reader, _ int64, _ string) (string, error) {
	if m.uploads[id] == nil {
		return "", storage.ErrUploadGone
	}
	m.uploads[id][n] = true
	return "e", nil
}

func (m *forgetfulS3) CompleteMultipart(_ context.Context, _, id string, parts []storage.MultipartPart) error {
	if m.uploads[id] == nil {
		return storage.ErrUploadGone
	}
	for _, p := range parts {
		if !m.uploads[id][p.Number] {
			return errors.New("InvalidPart")
		}
	}
	return nil
}

func (m *forgetfulS3) AbortMultipart(context.Context, string, string) error { return nil }

var multipartData = []byte("multipart data")

// savedUpload leaves a job with an upload "gone" whose only part is recorded as sent.
func savedUpload(t *testing.T, f mirrorFixture) (Worker, *Job) {
	t.Helper()
	var g int64
	if err := f.d.QueryRow(f.ctx, `INSERT INTO slm_generations (size, sha256, created_at, state) VALUES (0, '', 0, 'ready') RETURNING id`).Scan(&g); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: f.d}
	job, err := q.Enqueue(f.ctx, g, f.destA, 1, "copy", "big", "big")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(multipartData)
	if err := errors.Join(q.SaveUpload(f.ctx, job.ID, Upload{UploadID: "gone", PartSize: multipartPartSize}),
		q.SavePart(f.ctx, job.ID, Part{Number: 1, Size: int64(len(multipartData)), ETag: "e", SHA256: hex.EncodeToString(digest[:])})); err != nil {
		t.Fatal(err)
	}
	return Worker{Queue: q, Files: f.fs}, job
}

func copySaved(f mirrorFixture, w Worker, job *Job, s3 storage.Multipart) error {
	_, err := w.copyMultipart(f.ctx, job, "k", bytes.NewReader(multipartData), s3, int64(len(multipartData)))
	return err
}

func TestMultipartRecoversFromGoneUpload(t *testing.T) {
	f := newMirrorFixture(t)
	w, job := savedUpload(t, f)
	s3 := &forgetfulS3{uploads: map[string]map[int]bool{}}
	if err := copySaved(f, w, job, s3); !errors.Is(err, storage.ErrUploadGone) {
		t.Fatalf("first try: %v", err)
	}
	if err := copySaved(f, w, job, s3); err != nil {
		t.Fatalf("second try: %v", err)
	}
}

func TestMultipartDoesNotReuseCleanedUpParts(t *testing.T) {
	f := newMirrorFixture(t)
	w, job := savedUpload(t, f)
	if _, err := f.d.Exec(f.ctx, `UPDATE slm_jobs SET state='failed' WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.CleanupAbandoned(f.ctx, -time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := copySaved(f, w, job, &forgetfulS3{uploads: map[string]map[int]bool{}}); err != nil {
		t.Fatal(err)
	}
}

// Older versions removed the upload row only.
func TestMultipartDoesNotReuseOrphanParts(t *testing.T) {
	f := newMirrorFixture(t)
	w, job := savedUpload(t, f)
	if _, err := f.d.Exec(f.ctx, `DELETE FROM slm_job_uploads WHERE job_id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := copySaved(f, w, job, &forgetfulS3{uploads: map[string]map[int]bool{}}); err != nil {
		t.Fatal(err)
	}
}

func TestPartSizeFitsPartLimit(t *testing.T) {
	const limit = multipartPartSize * maxMultipartParts // 156.25 GiB
	for size, want := range map[int64]int64{
		1: 16 << 20, 16 << 20: 16 << 20, limit: 16 << 20, limit + 1: 17 << 20, 1 << 40: 105 << 20, 5 << 40: 525 << 20,
	} {
		got := partSizeFor(size)
		if parts := (size + got - 1) / got; got != want || parts > maxMultipartParts {
			t.Errorf("%d bytes: %d parts of %d, want parts of %d", size, parts, got, want)
		}
	}
}

// An upload that an older version began with parts too small for the file would fail at part 10,001 on every retry.
func TestMultipartRestartsUploadWithTooSmallParts(t *testing.T) {
	f := newMirrorFixture(t)
	w, job := savedUpload(t, f)
	size := multipartPartSize*maxMultipartParts + 1
	// The source is far shorter than size, so the copy stops at its first part.
	if _, err := w.copyMultipart(f.ctx, job, "k", bytes.NewReader(multipartData), &forgetfulS3{uploads: map[string]map[int]bool{}}, size); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	upload, err := w.Queue.Upload(f.ctx, job.ID)
	if err != nil || upload.UploadID == "gone" || upload.PartSize != partSizeFor(size) {
		t.Fatal(upload, err)
	}
	if parts, err := w.Queue.Parts(f.ctx, job.ID); err != nil || len(parts) != 0 {
		t.Fatal("parts of the old upload kept", parts, err)
	}
}
