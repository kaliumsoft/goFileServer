package dav

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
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

type propChange struct {
	Prop struct {
		Names []struct {
			XMLName xml.Name
		} `xml:",any"`
	} `xml:"DAV: prop"`
}

// proppatch refuses every property: the server stores no dead properties, and its live ones are read-only.
func (h *Handler) proppatch(w http.ResponseWriter, r *http.Request, u *users.User, t target) {
	n := h.lookup(w, r, u, t.path)
	if n == nil {
		return
	}
	var body struct {
		XMLName xml.Name     `xml:"DAV: propertyupdate"`
		Set     []propChange `xml:"DAV: set"`
		Remove  []propChange `xml:"DAV: remove"`
	}
	if err := xml.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, "bad PROPPATCH body", http.StatusBadRequest)
		return
	}
	var refused strings.Builder
	count := 0
	for _, c := range append(body.Set, body.Remove...) {
		for _, p := range c.Prop.Names {
			if count++; count > maxPropNames {
				http.Error(w, errTooManyProps.Error(), http.StatusBadRequest)
				return
			}
			refused.WriteString(elem(p.XMLName, ""))
		}
	}
	m := newMultistatus(w)
	m.b.WriteString("<d:response><d:href>" + escape(h.href(t.prefix, t.path, n.Entry.IsDir)) + "</d:href><d:propstat><d:prop>" +
		refused.String() + "</d:prop><d:status>HTTP/1.1 403 Forbidden</d:status></d:propstat></d:response>")
	m.send()
}
