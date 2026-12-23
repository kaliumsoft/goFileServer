package dav

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestDepthOneListingSlots(t *testing.T) {
	h, u := uploadHandler(t)
	const root = "/remote.php/dav/files/alice/"
	for range cap(listingSlots) {
		listingSlots <- struct{}{}
	}
	func() {
		defer func() {
			for len(listingSlots) > 0 {
				<-listingSlots
			}
		}()
		uploadRequest(t, h, u, "PROPFIND", root, "", http.StatusMultiStatus, "Depth", "0")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r := httptest.NewRequestWithContext(ctx, "PROPFIND", root, nil)
		r.Header.Set("Depth", "1")
		w := httptest.NewRecorder()
		h.propfind(w, r, u, target{prefix: root})
		if w.Body.Len() != 0 || len(listingSlots) != cap(listingSlots) {
			t.Fatal("canceled listing wrote a response or took another request's slot")
		}
	}()
	uploadRequest(t, h, u, "PROPFIND", root, "", http.StatusMultiStatus, "Depth", "1")
	if len(listingSlots) != 0 {
		t.Fatal("listing did not release its slot")
	}
}

func TestParsePropfindLimitsAndDeduplicates(t *testing.T) {
	body := func(n int, name func(int) string) string {
		var b strings.Builder
		b.WriteString(`<d:propfind xmlns:d="DAV:"><d:prop>`)
		for i := 0; i < n; i++ {
			b.WriteString("<" + name(i) + "/>")
		}
		b.WriteString(`</d:prop></d:propfind>`)
		return b.String()
	}
	same, err := parsePropfind(strings.NewReader(body(5000, func(int) string { return "a" })))
	if err != nil || len(same) != 1 {
		t.Fatalf("5000 copies of one name: %d names, %v", len(same), err)
	}
	if _, err := parsePropfind(strings.NewReader(body(maxPropNames+1, func(i int) string { return "p" + strconv.Itoa(i) }))); !errors.Is(err, errTooManyProps) {
		t.Fatalf("too many distinct names accepted: %v", err)
	}
	if got, err := parsePropfind(strings.NewReader(body(maxPropNames, func(i int) string { return "p" + strconv.Itoa(i) }))); err != nil || len(got) != maxPropNames {
		t.Fatalf("exactly the limit: %d, %v", len(got), err)
	}
}
