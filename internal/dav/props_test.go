package dav

import (
	"net/http"
	"strings"
	"testing"
)

func TestStoredProps(t *testing.T) {
	h, u := uploadHandler(t)
	const root = "/remote.php/dav/files/alice/"
	uploadRequest(t, h, u, "MKCOL", root+"d", "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", root+"d/a.jpg", "a", http.StatusCreated)
	patch := func(path, body string) {
		got := uploadRequest(t, h, u, "PROPPATCH", path, `<d:propertyupdate xmlns:d="DAV:" xmlns:e="urn:exif" xmlns:oc="http://owncloud.org/ns">`+body+`</d:propertyupdate>`, http.StatusMultiStatus)
		if !strings.Contains(got, "200 OK") {
			t.Fatal(got)
		}
	}
	has := func(path string, want ...string) {
		t.Helper()
		got := uploadRequest(t, h, u, "PROPFIND", path, "", http.StatusMultiStatus, "Depth", "0")
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: no %q in %s", path, w, got)
			}
		}
	}
	patch(root+"d/a.jpg", `<d:set><d:prop><e:camera>X &amp; Y</e:camera><e:tags><e:tag>sun</e:tag></e:tags><oc:favorite>1</oc:favorite></d:prop></d:set>`)
	has(root+"d/a.jpg", `<x:camera xmlns:x="urn:exif">X &amp; Y</x:camera>`, "sun", "<oc:favorite>1</oc:favorite>")

	uploadRequest(t, h, u, "COPY", root+"d", "", http.StatusCreated, "Destination", root+"copy")
	has(root+"copy/a.jpg", "X &amp; Y")
	uploadRequest(t, h, u, "MOVE", root+"d/a.jpg", "", http.StatusCreated, "Destination", root+"b.jpg")
	has(root+"b.jpg", "X &amp; Y")

	patch(root+"b.jpg", `<d:remove><d:prop><e:camera/></d:prop></d:remove>`)
	got := uploadRequest(t, h, u, "PROPFIND", root+"b.jpg", "", http.StatusMultiStatus, "Depth", "0")
	if strings.Contains(got, "camera") {
		t.Error("removed property still listed: " + got)
	}
	uploadRequest(t, h, u, "PROPPATCH", root+"b.jpg", `<nonsense/>`, http.StatusBadRequest)
}
