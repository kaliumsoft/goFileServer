package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/dbtest"
)

func TestDAVRootWithoutSlashAsksForLogin(t *testing.T) {
	ap, err := newServer(context.Background(), &config.Config{BaseURL: "http://example.com", DataDir: t.TempDir()}, dbtest.Open(t))
	if err != nil {
		t.Fatal(err)
	}
	defer ap.files.Close()
	rec := httptest.NewRecorder()
	ap.handler.ServeHTTP(rec, httptest.NewRequest("HEAD", "/remote.php/dav", nil))
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("got %d %v", rec.Code, rec.Header())
	}
}
