package ocs

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/vfs"
)

func envelope(t *testing.T, w *httptest.ResponseRecorder) (int, map[string]any) {
	t.Helper()
	var body struct {
		OCS struct {
			Meta map[string]any `json:"meta"`
		} `json:"ocs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not an OCS envelope: %v: %s", err, w.Body)
	}
	return w.Code, body.OCS.Meta
}

// v1 always answers HTTP 200 and success is statuscode 100; v2 mirrors the HTTP status.
func TestReplyEnvelopeVersions(t *testing.T) {
	for _, tc := range []struct {
		path      string
		code      int
		wantHTTP  int
		wantCode  float64
		wantState string
	}{
		{"/ocs/v1.php/cloud/user", 200, 200, 100, "ok"},
		{"/ocs/v1.php/cloud/user", 404, 200, 404, "failure"},
		{"/ocs/v2.php/cloud/user", 200, 200, 200, "ok"},
		{"/ocs/v2.php/cloud/user", 403, 403, 403, "failure"},
	} {
		w := httptest.NewRecorder()
		reply(w, httptest.NewRequest("GET", tc.path, nil), tc.code, nil)
		code, meta := envelope(t, w)
		if code != tc.wantHTTP || meta["statuscode"] != tc.wantCode || meta["status"] != tc.wantState {
			t.Fatalf("%s %d: HTTP %d meta %v", tc.path, tc.code, code, meta)
		}
	}
}

func TestUnknownRouteIsNotFound(t *testing.T) {
	h := &Handler{}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/ocs/v2.php/nope", nil))
	if _, meta := envelope(t, w); meta["statuscode"] != float64(404) {
		t.Fatalf("unknown route: %v", meta)
	}
}

func TestStatusAndCapabilitiesNeedNoLogin(t *testing.T) {
	w := httptest.NewRecorder()
	(&Handler{}).Status(w, httptest.NewRequest("GET", "/status.php", nil))
	if w.Code != 200 {
		t.Fatalf("status.php: %d", w.Code)
	}
	// Nextcloud and ownCloud clients check this product name.
	if !strings.Contains(w.Body.String(), `"productname":"Nextcloud"`) {
		t.Fatalf("status.php product name: %s", w.Body)
	}
	h := &Handler{}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/ocs/v2.php/cloud/capabilities", nil))
	if code, meta := envelope(t, w); code != 200 || meta["statuscode"] != float64(200) {
		t.Fatalf("capabilities: %d %v", code, meta)
	}
}

func TestAdvertisedVersion(t *testing.T) {
	for _, tc := range []struct{ set, long, short, numbers string }{
		{"", "35.0.4.0", "35.0.4", `"major":35,"micro":4,"minor":0`},
		{"31.2.5", "31.2.5.0", "31.2.5", `"major":31,"micro":5,"minor":2`},
		{"32.1.0.7", "32.1.0.7", "32.1.0", `"major":32,"micro":0,"minor":1`},
	} {
		h := &Handler{Version: tc.set}
		w := httptest.NewRecorder()
		h.Status(w, httptest.NewRequest("GET", "/status.php", nil))
		for _, want := range []string{`"version":"` + tc.long + `"`, `"versionstring":"` + tc.short + `"`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("%q status.php lacks %s: %s", tc.set, want, w.Body)
			}
		}
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/ocs/v2.php/cloud/capabilities", nil))
		for _, want := range []string{tc.numbers, `"string":"` + tc.short + `"`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Fatalf("%q capabilities lack %s: %s", tc.set, want, w.Body)
			}
		}
	}
}

func TestExpireDate(t *testing.T) {
	got, ok := expireDate("2027-03-01")
	want := time.Date(2027, 3, 1, 23, 59, 59, 0, time.UTC).Unix()
	if !ok || got != want {
		t.Fatalf("expire 2027-03-01: %d %v, want %d", got, ok, want)
	}
	if got, ok := expireDate("2027-03-01T10:00:00Z"); !ok || got != want {
		t.Fatalf("timestamp suffix not ignored: %d %v", got, ok)
	}
	if got, ok := expireDate(""); !ok || got != 0 {
		t.Fatalf("empty clears: %d %v", got, ok)
	}
	if _, ok := expireDate("tomorrow"); ok {
		t.Fatal("bad date accepted")
	}
}

func TestShareStatusMapping(t *testing.T) {
	for err, want := range map[error]int{
		vfs.ErrForbidden:    403,
		vfs.ErrInvalidShare: 400,
		files.ErrNotExist:   404,
		errors.New("other"): 500,
	} {
		if got := shareStatus(err); got != want {
			t.Fatalf("%v -> %d, want %d", err, got, want)
		}
	}
}
