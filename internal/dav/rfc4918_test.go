package dav

import (
	"net/http"
	"strings"
	"testing"
)

func TestRFC4918(t *testing.T) {
	h, u := uploadHandler(t)
	const root = "/remote.php/dav/files/alice/"
	const file = root + "a.txt"
	uploadRequest(t, h, u, "PUT", file, "a", http.StatusCreated)

	etag := func() string {
		got := uploadRequest(t, h, u, "PROPFIND", file, `<propfind xmlns="DAV:"><prop><getetag/></prop></propfind>`, http.StatusMultiStatus, "Depth", "0")
		_, rest, _ := strings.Cut(got, "<d:getetag>")
		v, _, _ := strings.Cut(rest, "</d:getetag>")
		return strings.ReplaceAll(v, "&#34;", `"`)
	}
	uploadRequest(t, h, u, "PUT", file, "b", http.StatusPreconditionFailed, "If", `(["nope"])`)
	uploadRequest(t, h, u, "PUT", file, "b", http.StatusPreconditionFailed, "If", `(Not [`+etag()+`])`)
	uploadRequest(t, h, u, "PUT", file, "b", http.StatusPreconditionFailed, "If", `(<DAV:no-lock>)`)
	uploadRequest(t, h, u, "PUT", file, "b", http.StatusNoContent, "If", `<http://example.com`+file+`> ([`+etag()+`])`)
	uploadRequest(t, h, u, "PUT", file, "c", http.StatusNoContent, "If", `(<DAV:no-lock>) (Not <DAV:no-lock>)`)

	got := uploadRequest(t, h, u, "PROPPATCH", file, `<propertyupdate xmlns="DAV:"><set><prop><getetag>1</getetag><x xmlns="urn:y">1</x></prop></set></propertyupdate>`, http.StatusMultiStatus)
	if !strings.Contains(got, "403 Forbidden") || !strings.Contains(got, "424 Failed Dependency") {
		t.Error(got)
	}
	got = uploadRequest(t, h, u, "PROPFIND", file, `<propfind xmlns="DAV:"><prop><foo xmlns=""/></prop></propfind>`, http.StatusMultiStatus, "Depth", "0")
	if !strings.Contains(got, "<foo/>") {
		t.Error(got)
	}
	got = uploadRequest(t, h, u, "PROPFIND", file, `<propfind xmlns="DAV:"><propname/></propfind>`, http.StatusMultiStatus, "Depth", "0")
	if !strings.Contains(got, "<d:getetag/>") {
		t.Error(got)
	}
	uploadRequest(t, h, u, "LOCK", file, `<lockinfo xmlns="DAV:"><lockscope><shared/></lockscope><locktype><write/></locktype></lockinfo>`, http.StatusForbidden)
	uploadRequest(t, h, u, "LOCK", file, `<lockinfo xmlns="DAV:"><lockscope><exclusive/></lockscope><locktype><write/></locktype></lockinfo>`, http.StatusOK)
	got = uploadRequest(t, h, u, "PROPFIND", file, "", http.StatusMultiStatus, "Depth", "0")
	if !strings.Contains(got, "<d:supportedlock>") || !strings.Contains(got, "opaquelocktoken:") {
		t.Error(got)
	}
	uploadRequest(t, h, u, "MKCOL", root+"dir", "", http.StatusCreated)
	uploadRequest(t, h, u, "PUT", root+"dir/in.txt", "x", http.StatusCreated)
	uploadRequest(t, h, u, "COPY", root+"dir", "", http.StatusCreated, "Destination", root+"shallow", "Depth", "0")
	uploadRequest(t, h, u, "GET", root+"shallow/in.txt", "", http.StatusNotFound)
	uploadRequest(t, h, u, "COPY", root+"dir", "", http.StatusPreconditionFailed, "Destination", root+"shallow", "Depth", "0", "Overwrite", "F")
}
