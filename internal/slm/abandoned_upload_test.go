package slm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"kaliumstorage/internal/dbtest"
)

// cleanupAbandoned runs one pass over two old uploads on the given S3 stub and returns the object keys left.
func cleanupAbandoned(t *testing.T, s3 http.HandlerFunc) ([]string, error) {
	t.Helper()
	ctx := context.Background()
	srv := httptest.NewServer(s3)
	t.Cleanup(srv.Close)
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := `{"Endpoint":"` + strings.TrimPrefix(srv.URL, "http://") + `","Bucket":"photos","AccessKey":"a","SecretKey":"b","PathStyle":true,"Region":"us-east-1"}`
	var sid int64
	if err := d.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('s3', ?) RETURNING id`, cfg).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	q := Queue{DB: d}
	for _, k := range []string{"one", "two"} {
		var g int64
		if err := d.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state) VALUES (0, '', 0, 'ready') RETURNING id`).Scan(&g); err != nil {
			t.Fatal(err)
		}
		job, err := q.Enqueue(ctx, g, sid, 1, "copy", k, k)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.SaveUpload(ctx, job.ID, Upload{UploadID: "upload-" + k, PartSize: 16 << 20}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(ctx, `UPDATE slm_jobs SET state='failed'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `UPDATE slm_job_uploads SET created_at=1`); err != nil {
		t.Fatal(err)
	}
	cleanupErr := (Worker{Queue: q, Files: mustFiles(t, d)}).CleanupAbandoned(ctx, 24*time.Hour)
	rows, err := d.Query(ctx, `SELECT j.dedupe_key FROM slm_job_uploads u JOIN slm_jobs j ON j.id=u.job_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var left []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		left = append(left, k)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return left, cleanupErr
}

func TestCleanupAbandonedDropsUploadTheBucketForgot(t *testing.T) {
	left, err := cleanupAbandoned(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("uploadId"), r.Method == http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
		default:
			w.Write([]byte(`<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`))
		}
	})
	if err != nil || len(left) != 0 {
		t.Fatalf("rows left %v, err = %v", left, err)
	}
}

func TestCleanupAbandonedGoesOnAfterAnError(t *testing.T) {
	var mu sync.Mutex
	broken := "" // whichever upload is aborted first, as the rows have no order
	left, err := cleanupAbandoned(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		id := r.URL.Query().Get("uploadId")
		if broken == "" {
			broken = id
		}
		if id == broken {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if err == nil || len(left) != 1 || "upload-"+left[0] != broken {
		t.Fatalf("rows left %v, broken %q, err = %v", left, broken, err)
	}
}

func TestCleanupAbandonedKeepsRowsWhenBucketIsMissing(t *testing.T) {
	left, err := cleanupAbandoned(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`<Error><Code>NoSuchBucket</Code></Error>`))
	})
	if err == nil || len(left) != 2 {
		t.Fatalf("rows left %v, err = %v", left, err)
	}
}
