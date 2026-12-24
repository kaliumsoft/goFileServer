package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// refusingS3 holds the object "a" and refuses every change except, if copies is set, the calls of a copy.
func refusingS3(t *testing.T, copies bool) *S3 {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch q := r.URL.Query(); {
		case r.Method == http.MethodHead:
			w.Header().Set("Content-Length", "1")
			w.Header().Set("Last-Modified", time.Unix(1700000000, 0).UTC().Format(http.TimeFormat))
			w.Header().Set("ETag", `"e"`)
		case r.Method == http.MethodGet:
			fmt.Fprint(w, `<ListBucketResult></ListBucketResult>`)
		case copies && r.Method == http.MethodPost && q.Has("uploads"):
			fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>`)
		case copies && r.Method == http.MethodPut:
			fmt.Fprint(w, `<CopyPartResult><ETag>"e"</ETag></CopyPartResult>`)
		case copies && r.Method == http.MethodPost && q.Has("uploadId"):
			fmt.Fprint(w, `<CompleteMultipartUploadResult><Bucket>bkt</Bucket><ETag>"e"</ETag></CompleteMultipartUploadResult>`)
		default:
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<Error><Code>AccessDenied</Code></Error>`)
		}
	}))
	t.Cleanup(srv.Close)
	s, err := NewS3(s3Config{Endpoint: strings.TrimPrefix(srv.URL, "http://"), Bucket: "bkt", Region: "us-east-1", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestS3RenameReportsSourceLeft(t *testing.T) {
	for _, copies := range []bool{true, false} {
		err := refusingS3(t, copies).Rename(context.Background(), "a", "b")
		if err == nil || errors.Is(err, ErrSourceLeft) != copies {
			t.Errorf("copies %v: %v", copies, err)
		}
	}
}
