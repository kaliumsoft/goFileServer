package dav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

var ifParts = regexp.MustCompile(`<[^>]*>|\[[^\]]*\]|\(|\)|(?i:not)`)

// ifHolds evaluates the If header (RFC 4918 section 10.4): true when any of its lists holds. A list about a
// resource outside the file tree, such as a chunk of an upload, is taken to hold.
func (h *Handler) ifHolds(r *http.Request, u *users.User) bool {
	resource := r.URL.Path
	lists, inList, holds, not := 0, false, false, false
	for _, part := range ifParts.FindAllString(r.Header.Get("If"), -1) {
		switch {
		case part == "(":
			inList, holds, not = true, true, false
		case part == ")":
			if inList && holds {
				return true
			}
			inList = false
			lists++
		case !inList:
			if strings.HasPrefix(part, "<") {
				resource = ""
				if tag, err := url.Parse(strings.Trim(part, "<>")); err == nil {
					resource = strings.TrimPrefix(tag.Path, h.BasePath)
				}
			}
		case strings.EqualFold(part, "not"):
			not = true
		default:
			if t, ok := parse(u, resource); ok && h.ifState(r, u, t.path, part) == not {
				holds = false
			}
			not = false
		}
	}
	return lists == 0
}

// ifState reports whether the resource at p is in one state of an If list: a lock token or an [entity tag].
func (h *Handler) ifState(r *http.Request, u *users.User, p, state string) bool {
	if tag, ok := strings.CutPrefix(state, "["); ok {
		n, err := h.FS.Stat(r.Context(), u, p)
		return err == nil && strings.TrimPrefix(strings.TrimSuffix(tag, "]"), "W/") == quote(n.Entry.ETag)
	}
	key, err := h.FS.LockKey(r.Context(), u, p)
	if err != nil {
		return false
	}
	for _, l := range h.FS.DAVLocks.On(key) {
		if l.Token == strings.Trim(state, "<>") {
			return true
		}
	}
	return false
}

const supportedLock = `<d:lockentry><d:lockscope><d:exclusive/></d:lockscope><d:locktype><d:write/></d:locktype></d:lockentry>`

// lockProps are supportedlock and lockdiscovery. Only the lock's owner sees its token: any holder of it may write.
func (h *Handler) lockProps(n *vfs.Node, u *users.User) []prop {
	var active strings.Builder
	for _, l := range h.FS.DAVLocks.On(vfs.LockKeyOf(n.Entry.StorageID, n.Entry.Path)) {
		depth := "0"
		if l.Infinity {
			depth = "infinity"
		}
		active.WriteString("<d:activelock><d:locktype><d:write/></d:locktype><d:lockscope><d:exclusive/></d:lockscope><d:depth>" +
			depth + "</d:depth><d:owner>" + escape(l.Owner) + "</d:owner><d:timeout>Second-" +
			strconv.Itoa(int(time.Until(l.Expires).Seconds())) + "</d:timeout>")
		if l.User == u.Username {
			active.WriteString("<d:locktoken><d:href>" + escape(l.Token) + "</d:href></d:locktoken>")
		}
		active.WriteString("</d:activelock>")
	}
	return []prop{
		{xml.Name{Space: nsDAV, Local: "supportedlock"}, supportedLock},
		{xml.Name{Space: nsDAV, Local: "lockdiscovery"}, active.String()},
	}
}

// parseProppatch returns the property changes of a PROPPATCH body, in document order.
func parseProppatch(body io.Reader) ([]vfs.PropChange, error) {
	dec := xml.NewDecoder(body)
	var out []vfs.PropChange
	var remove, inProp bool
	root := false
	for {
		tok, err := dec.Token()
		if err == io.EOF && root {
			return out, nil
		}
		if err != nil {
			return nil, errBadProppatch
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch {
			case !root:
				if t.Name != (xml.Name{Space: nsDAV, Local: "propertyupdate"}) {
					return nil, errBadProppatch
				}
				root = true
			case inProp:
				value, err := innerXML(dec)
				if err != nil || len(out) >= vfs.MaxProps || len(t.Name.Local) > vfs.MaxPropName || len(t.Name.Space) > vfs.MaxPropName {
					return nil, errBadProppatch
				}
				out = append(out, vfs.PropChange{Prop: vfs.Prop{Name: t.Name, Value: value}, Remove: remove})
			case t.Name.Space == nsDAV && t.Name.Local == "prop":
				inProp = true
			case t.Name.Space == nsDAV:
				remove = t.Name.Local == "remove"
			}
		case xml.EndElement:
			if t.Name.Space == nsDAV && t.Name.Local == "prop" {
				inProp = false
			}
		}
	}
}

var errBadProppatch = errors.New("bad PROPPATCH body")

// innerXML re-encodes the content of the element just opened, with every namespace declared where it is used.
func innerXML(dec *xml.Decoder) (string, error) {
	var b bytes.Buffer
	enc := xml.NewEncoder(&b)
	for depth := 0; ; {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			t.Attr = slices.DeleteFunc(t.Attr, func(a xml.Attr) bool { return a.Name.Space == "xmlns" || a.Name.Local == "xmlns" })
			tok = t
		case xml.EndElement:
			if depth == 0 {
				err := enc.Flush()
				if b.Len() > vfs.MaxPropValue {
					err = errBadProppatch
				}
				return b.String(), err
			}
			depth--
		case xml.CharData:
		default:
			continue
		}
		if err := enc.EncodeToken(tok); err != nil {
			return "", err
		}
		if b.Len() > vfs.MaxPropValue {
			return "", errBadProppatch
		}
	}
}

var favoriteName = xml.Name{Space: nsOC, Local: "favorite"}

// protected reports a property the server computes: a client cannot set it. oc:favorite is the exception.
func protected(n xml.Name) bool {
	_, known := prefixes[n.Space]
	return known && n != favoriteName
}

// proppatch sets and removes stored properties, all or none (RFC 4918 section 9.2).
func (h *Handler) proppatch(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	n := h.lookup(w, r, u, t.path)
	if n == nil {
		return
	}
	changes, err := parseProppatch(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var stored []vfs.PropChange
	var favorite *bool
	var refused, others strings.Builder
	for _, c := range changes {
		switch {
		case protected(c.Name):
			refused.WriteString(elem(c.Name, ""))
			continue
		case c.Name == favoriteName:
			on := !c.Remove && c.Value == "1"
			favorite = &on
		default:
			stored = append(stored, c)
		}
		others.WriteString(elem(c.Name, ""))
	}
	status := "200 OK"
	if refused.Len() > 0 {
		status = "424 Failed Dependency"
	} else {
		if len(stored) > 0 {
			err = h.FS.SetProps(r.Context(), u, t.path, stored)
		}
		if err == nil && favorite != nil {
			err = h.FS.SetFavorite(r.Context(), u, t.path, *favorite)
		}
		if err != nil {
			fail(w, r, err)
			return
		}
	}
	m := newMultistatus(w)
	m.b.WriteString("<d:response><d:href>" + escape(h.href(t.prefix, t.path, n.Entry.IsDir)) + "</d:href>")
	for _, ps := range []struct{ props, status string }{{refused.String(), "403 Forbidden"}, {others.String(), status}} {
		if ps.props != "" {
			m.b.WriteString("<d:propstat><d:prop>" + ps.props + "</d:prop><d:status>HTTP/1.1 " + ps.status + "</d:status></d:propstat>")
		}
	}
	m.b.WriteString("</d:response>")
	m.send()
}
