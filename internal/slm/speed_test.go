package slm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"kaliumstorage/internal/storage"
)

// The counter of sent bytes is process-wide: these tests reset it and must not run in parallel.

func TestCopiedBytesCountEachSentFileOnce(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	TakeCopiedBytes()
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	if n := TakeCopiedBytes(); n != 5 {
		t.Fatalf("copied %d bytes, want 5", n)
	}
}

func TestCopiedBytesSkipReusedFile(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "hello", 10)
	f.place(t, f.key, "hello")
	TakeCopiedBytes()
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	wantCopies(t, f.mirrorFixture, f.p, 1, 0)
	if n := TakeCopiedBytes(); n != 0 {
		t.Fatalf("copied %d bytes, want 0", n)
	}
}

func TestCopiedBytesWriteReaderCannotSeek(t *testing.T) {
	f := newReuseFixture(t)
	s := f.useStore(t, "")
	f.put(t, "a.txt", "hello", 10)
	TakeCopiedBytes()
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	if n := TakeCopiedBytes(); n != 5 || s.seekable {
		t.Fatalf("copied %d bytes, seekable %v", n, s.seekable)
	}
}

// rewindingS3 reads each part, and with rewind reads it again as the S3 client does after a failed request.
type rewindingS3 struct {
	forgetfulS3
	rewind bool
}

func (m *rewindingS3) UploadPart(_ context.Context, _, _ string, _ int, r io.Reader, _ int64, _ string) (string, error) {
	seeker, ok := r.(io.Seeker)
	if !ok {
		return "", errors.New("part reader cannot seek")
	}
	first, err := io.ReadAll(r)
	if err != nil || !m.rewind {
		return "e", err
	}
	if _, err := seeker.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	again, err := io.ReadAll(r)
	if !bytes.Equal(first, again) {
		return "", errors.New("part differs after rewinding")
	}
	return "e", err
}

func (m *rewindingS3) CompleteMultipart(context.Context, string, string, []storage.MultipartPart) error {
	return nil
}

func TestCopiedBytesMultipart(t *testing.T) {
	size := int64(len(multipartData))
	for name, c := range map[string]struct {
		rewind, resume bool
		want           int64
	}{
		"once":    {want: size},
		"rewound": {rewind: true, want: 2 * size},
		"resumed": {resume: true, want: size - 4},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMirrorFixture(t)
			w, job := savedUpload(t, f)
			// savedUpload records all of the data as sent part 1: start over.
			if err := w.Queue.DeleteUpload(f.ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if c.resume {
				digest := sha256.Sum256(multipartData[:4])
				if err := errors.Join(w.Queue.SaveUpload(f.ctx, job.ID, Upload{UploadID: "u", PartSize: 4}),
					w.Queue.SavePart(f.ctx, job.ID, Part{Number: 1, Size: 4, ETag: "e", SHA256: hex.EncodeToString(digest[:])})); err != nil {
					t.Fatal(err)
				}
			}
			s3 := &rewindingS3{forgetfulS3: forgetfulS3{uploads: map[string]map[int]bool{}}, rewind: c.rewind}
			TakeCopiedBytes()
			if err := copySaved(f, w, job, s3); err != nil {
				t.Fatal(err)
			}
			if n := TakeCopiedBytes(); n != c.want {
				t.Fatalf("copied %d bytes, want %d", n, c.want)
			}
		})
	}
}
