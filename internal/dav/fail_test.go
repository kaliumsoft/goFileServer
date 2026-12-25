package dav

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"ncclone/internal/files"
)

func TestFailTierUnavailableIsTemporary(t *testing.T) {
	for _, c := range []struct {
		err   error
		code  int
		retry string
	}{
		{fmt.Errorf("copy: %w", files.ErrTierUnavailable), http.StatusServiceUnavailable, "60"},
		{errors.New("disk on fire"), http.StatusInternalServerError, ""},
	} {
		w := httptest.NewRecorder()
		fail(w, httptest.NewRequest(http.MethodGet, "/a.txt", nil), c.err)
		if w.Code != c.code || w.Header().Get("Retry-After") != c.retry {
			t.Errorf("%v: status %d, Retry-After %q, want %d, %q", c.err, w.Code, w.Header().Get("Retry-After"), c.code, c.retry)
		}
	}
}
