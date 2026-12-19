package dav

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// An uploaded page must never run script on our origin: it is sandboxed, not sniffed, and sent as a download.
func TestSafeDownloadStopsUploadedPagesRunningScript(t *testing.T) {
	for _, name := range []string{"page.html", "drawing.svg", "page.xhtml"} {
		rec := httptest.NewRecorder()
		SafeDownload(rec, name)
		h := rec.Header()
		if got := h.Get("Content-Security-Policy"); got != "sandbox; default-src 'none'" {
			t.Fatalf("%s: CSP = %q", name, got)
		}
		if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("%s: nosniff = %q", name, got)
		}
		if got := h.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
			t.Fatalf("%s: Content-Disposition = %q", name, got)
		}
	}
}
