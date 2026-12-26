package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
)

func TestMultipartReportsUploadGone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`<Error><Code>NoSuchUpload</Code></Error>`))
	}))
	defer srv.Close()
	b, err := openS3(`{"Endpoint":"` + strings.TrimPrefix(srv.URL, "http://") + `","Bucket":"photos","AccessKey":"a","SecretKey":"b","PathStyle":true,"Region":"us-east-1"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := b.(Multipart)
	ctx := context.Background()
	_, partErr := m.UploadPart(ctx, "k", "gone", 1, strings.NewReader("x"), 1, "")
	completeErr := m.CompleteMultipart(ctx, "k", "gone", []MultipartPart{{Number: 1, ETag: "e"}})
	for _, err := range []error{partErr, completeErr} {
		var original minio.ErrorResponse
		if !errors.Is(err, ErrUploadGone) || !errors.As(err, &original) {
			t.Errorf("err = %v, want ErrUploadGone with the original error", err)
		}
	}
}
