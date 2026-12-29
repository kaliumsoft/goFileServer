package dav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

const (
	nsDAV = "DAV:"
	nsOC  = "http://owncloud.org/ns"
	nsNC  = "http://nextcloud.org/ns"
)

var prefixes = map[string]string{nsDAV: "d", nsOC: "oc", nsNC: "nc"}

// maxPropNames bounds the distinct property names one PROPFIND may ask for: each unknown name costs a 404 entry per
// listed item, so an unbounded list multiplies into a huge response.
const maxPropNames = 256

var errTooManyProps = errors.New("too many properties requested")

// propNamesOnly stands for a <propname/> request: names without values.
var propNamesOnly = xml.Name{Local: "propname", Space: "\x00"}

// parsePropfind returns the requested property names (without duplicates); nil means allprop.
func parsePropfind(body io.Reader) ([]xml.Name, error) {
	dec := xml.NewDecoder(body)
	var names []xml.Name
	seen := map[xml.Name]bool{}
	depth, propDepth := 0, -1
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch {
			case propDepth >= 0 && depth == propDepth+1:
				if !seen[t.Name] {
					if len(names) >= maxPropNames {
						return nil, errTooManyProps
					}
					seen[t.Name] = true
					names = append(names, t.Name)
				}
			case t.Name.Space == nsDAV && t.Name.Local == "prop" && propDepth < 0:
				propDepth = depth
			case t.Name.Space == nsDAV && t.Name.Local == "allprop":
				return nil, nil
			case t.Name.Space == nsDAV && t.Name.Local == "propname":
				return []xml.Name{propNamesOnly}, nil
			}
		case xml.EndElement:
			depth--
		}
	}
}

func escape(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

type prop struct {
	name  xml.Name
	inner string // already-escaped inner XML
}

// props returns all properties we know for e. perms are the oc:permissions letters.
func (h *Handler) props(e *files.Entry, u *users.User, perms, quota string) []prop {
	p := func(ns, local, inner string) prop { return prop{xml.Name{Space: ns, Local: local}, inner} }
	out := []prop{
		p(nsDAV, "getlastmodified", time.Unix(e.MTime, 0).UTC().Format(http.TimeFormat)),
		p(nsDAV, "getetag", escape(quote(e.ETag))),
		p(nsOC, "id", h.Files.OCID(e.ID)),
		p(nsOC, "fileid", strconv.FormatInt(e.ID, 10)),
		p(nsOC, "permissions", perms),
		p(nsOC, "size", strconv.FormatInt(e.Size, 10)),
		p(nsOC, "share-types", ""),
		p(nsOC, "owner-id", escape(u.Username)),
		p(nsOC, "owner-display-name", escape(u.DisplayName)),
		p(nsOC, "favorite", "0"),
		p(nsNC, "has-preview", strconv.FormatBool(!e.IsDir && files.Previewable(e.Path, e.Size))),
		p(nsNC, "is-encrypted", "0"),
	}
	if e.IsDir {
		return append(out,
			p(nsDAV, "resourcetype", "<d:collection/>"),
			p(nsDAV, "quota-used-bytes", strconv.FormatInt(e.Size, 10)),
			p(nsDAV, "quota-available-bytes", quota),
		)
	}
	sum, cs := e.Checksum, ""
	if sum == "" && e.SHA256 != "" { // one type only: Nextcloud clients take a changed type for changed content
		sum = "SHA256:" + e.SHA256
	}
	if sum != "" {
		cs = "<oc:checksum>" + escape(sum) + "</oc:checksum>"
	}
	return append(out,
		p(nsDAV, "resourcetype", ""),
		p(nsDAV, "getcontentlength", strconv.FormatInt(e.Size, 10)),
		p(nsDAV, "getcontenttype", escape(contentType(e.Name))),
		p(nsOC, "checksums", cs),
	)
}

func elem(n xml.Name, inner string) string {
	if pre, ok := prefixes[n.Space]; ok {
		if inner == "" {
			return "<" + pre + ":" + n.Local + "/>"
		}
		return "<" + pre + ":" + n.Local + ">" + inner + "</" + pre + ":" + n.Local + ">"
	}
	if n.Space == "" { // a prefix cannot be bound to no namespace
		if inner == "" {
			return "<" + n.Local + "/>"
		}
		return "<" + n.Local + ">" + inner + "</" + n.Local + ">"
	}
	if inner == "" {
		return `<x:` + n.Local + ` xmlns:x="` + escape(n.Space) + `"/>`
	}
	return `<x:` + n.Local + ` xmlns:x="` + escape(n.Space) + `">` + inner + `</x:` + n.Local + `>`
}

// multistatusFlush is how much XML is buffered before it is written: a large folder is streamed, not built in memory.
const multistatusFlush = 64 << 10

// multistatus writes <d:response> elements to w, a chunk at a time. The status line goes out with the first chunk,
// so every caller must add its entries before any error reply.
type multistatus struct {
	w       http.ResponseWriter
	b       strings.Builder
	started bool
}

func newMultistatus(w http.ResponseWriter) *multistatus {
	m := &multistatus{w: w}
	m.b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns" xmlns:nc="http://nextcloud.org/ns">`)
	return m
}

// add writes one response. want nil = return everything we have.
func (m *multistatus) add(href string, have []prop, want []xml.Name) {
	m.b.WriteString("<d:response><d:href>" + escape(href) + "</d:href>")
	var ok, missing strings.Builder
	if want == nil || len(want) == 1 && want[0] == propNamesOnly {
		for _, p := range have {
			if want != nil {
				p.inner = ""
			}
			ok.WriteString(elem(p.name, p.inner))
		}
	} else {
		for _, n := range want {
			found := false
			for _, p := range have {
				if p.name == n {
					ok.WriteString(elem(p.name, p.inner))
					found = true
					break
				}
			}
			if !found {
				missing.WriteString(elem(n, ""))
			}
		}
	}
	if ok.Len() > 0 {
		m.b.WriteString("<d:propstat><d:prop>" + ok.String() + "</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>")
	}
	if missing.Len() > 0 {
		m.b.WriteString("<d:propstat><d:prop>" + missing.String() + "</d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat>")
	}
	m.b.WriteString("</d:response>")
	if m.b.Len() >= multistatusFlush {
		m.flush()
	}
}

func (m *multistatus) flush() {
	if !m.started {
		m.started = true
		m.w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		m.w.WriteHeader(http.StatusMultiStatus)
	}
	io.WriteString(m.w, m.b.String())
	m.b.Reset()
}

func (m *multistatus) send() {
	m.b.WriteString("</d:multistatus>")
	m.flush()
}

// href builds an escaped URL path for a user-view path.
func (h *Handler) href(prefix, p string, dir bool) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	out := h.BasePath + prefix + "/" + strings.Join(segs, "/")
	if dir && p != "" {
		out += "/"
	}
	return out
}

// depth reads the Depth header. Missing counts as 1; infinity is refused like Nextcloud does.
func depth(w http.ResponseWriter, r *http.Request) (int, bool) {
	switch r.Header.Get("Depth") {
	case "0":
		return 0, true
	case "1", "":
		return 1, true
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><d:error xmlns:d="DAV:"><d:propfind-finite-depth/></d:error>`)
	return 0, false
}

// permissions renders vfs bits as oc:permissions letters, the way Nextcloud's Sabre Node does:
// S shared-with-me, R reshare, M mounted, G read, D delete, NV rename/move, W write file, CK create in folder.
func permissions(n *vfs.Node, u *users.User) string {
	var b strings.Builder
	foreign := n.OwnerID != u.ID
	if foreign && n.OwnerID != 0 {
		b.WriteString("S")
	}
	if n.Permissions&vfs.SharePermission != 0 {
		b.WriteString("R")
	}
	if foreign {
		b.WriteString("M")
	}
	if n.Permissions&vfs.Read != 0 {
		b.WriteString("G")
	}
	if n.Permissions&vfs.Delete != 0 && !n.MountRoot {
		b.WriteString("D")
	}
	if n.Permissions&vfs.Update != 0 && !n.MountRoot {
		b.WriteString("NV")
	}
	if n.Entry.IsDir {
		if n.Permissions&vfs.Create != 0 {
			b.WriteString("CK")
		}
	} else if n.Permissions&vfs.Update != 0 {
		b.WriteString("W")
	}
	return b.String()
}

func (h *Handler) propfind(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	d, ok := depth(w, r)
	if !ok {
		return
	}
	want, err := parsePropfind(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad PROPFIND body", http.StatusBadRequest)
		return
	}
	var n *vfs.Node
	var kids []*vfs.Node
	if d == 1 {
		n, kids, err = h.FS.Children(r.Context(), u, t.path)
		if errors.Is(err, files.ErrNotDir) {
			n, err = h.FS.Stat(r.Context(), u, t.path)
		}
	} else if t.path == "" { // the client polls the root ETag to notice on-disk changes
		n, err = h.FS.Refresh(r.Context(), u, t.path)
	} else {
		n, err = h.FS.Stat(r.Context(), u, t.path)
	}
	if errors.Is(err, files.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	all, ok := h.nodeProps(w, r, u, append([]*vfs.Node{n}, kids...))
	if !ok {
		return
	}
	m := newMultistatus(w)
	m.add(h.href(t.prefix, t.path, n.Entry.IsDir), all(n), want)
	for _, k := range kids {
		m.add(h.href(t.prefix, k.ViewPath, k.Entry.IsDir), all(k), want)
	}
	m.send()
}

// nodeProps loads what the listing of nodes needs and returns the properties of each. false = it replied with an error.
func (h *Handler) nodeProps(w http.ResponseWriter, r *http.Request, u *users.User, nodes []*vfs.Node) (func(*vfs.Node) []prop, bool) {
	room, err := h.FS.QuotaRoom(r.Context(), u)
	if err != nil {
		fail(w, r, err)
		return nil, false
	}
	quota := "-3" // -3: no quota (Nextcloud reads it as unlimited)
	if room >= 0 {
		quota = strconv.FormatInt(room, 10)
	}
	ids := make([]int64, len(nodes))
	for i, n := range nodes {
		ids[i] = n.Entry.ID
	}
	stored, err := h.FS.Props(r.Context(), ids)
	if err != nil {
		fail(w, r, err)
		return nil, false
	}
	favorites, err := h.FS.FavoriteIDs(r.Context(), u)
	if err != nil {
		fail(w, r, err)
		return nil, false
	}
	return func(n *vfs.Node) []prop {
		out := append(h.props(n.Entry, u, permissions(n, u), quota), h.lockProps(n, u)...)
		if favorites[n.Entry.ID] {
			for i := range out {
				if out[i].name == favoriteName {
					out[i].inner = "1"
				}
			}
		}
		for _, p := range stored[n.Entry.ID] {
			out = append(out, prop{p.Name, p.Value})
		}
		return out
	}, true
}
