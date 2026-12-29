package dav

// The DAV root and the SEARCH (RFC 5323 basicsearch) the Nextcloud mobile apps send to it.

import (
	"encoding/xml"
	"errors"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/users"
	"ncclone/internal/vfs"
)

const (
	// shortcut: one answer holds at most this many items, the newest ones; the apps page the gallery well below it.
	maxSearchResults = 1000
	maxSearchSkip    = 100_000
	// maxConditions bounds the work one query costs for each indexed file.
	maxConditions = 16
)

// rootPropfind lists the DAV root the way Nextcloud's RootCollection does, with the collections served here.
func (h *Handler) rootPropfind(w http.ResponseWriter, r *http.Request, u *users.User) {
	want, err := parsePropfind(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad PROPFIND body", http.StatusBadRequest)
		return
	}
	root := h.BasePath + public(r.Context(), rootPath)
	have := []prop{
		{xml.Name{Space: nsDAV, Local: "resourcetype"}, "<d:collection/>"},
		{xml.Name{Space: nsDAV, Local: "current-user-principal"}, "<d:href>" + escape(root+"principals/users/"+u.Username+"/") + "</d:href>"},
	}
	m := newMultistatus(w)
	m.add(root, have, want)
	if r.Header.Get("Depth") != "0" { // infinity counts as 1
		for _, name := range []string{"files", "uploads", "trashbin", "versions"} {
			m.add(root+name+"/", have, want)
		}
	}
	m.send()
}

// xmlNode is any XML element with what is below it.
type xmlNode struct {
	XMLName xml.Name
	Text    string    `xml:",chardata"`
	Nodes   []xmlNode `xml:",any"`
}

// child is the first element below n called name. Only local names are compared: the apps' XML libraries are not
// consistent about the oc namespace.
func (n xmlNode) child(name string) xmlNode {
	for _, c := range n.Nodes {
		if c.XMLName.Local == name {
			return c
		}
	}
	return xmlNode{}
}

type item struct {
	path  string // view path
	mtime int64
	isDir bool
}

type query struct {
	want        []xml.Name
	folder      string // scope, "" = the whole tree
	where       func(item) bool
	favorites   bool
	fileID      int64 // 0 = not a lookup by id
	skip, limit int
	conditions  int
}

var (
	errQuery      = errors.New("unsupported search query")
	errOtherScope = errors.New("search scope is not the user's own files")
)

func parseSearch(root xmlNode, username string) (*query, error) {
	basic := root.child("basicsearch")
	if root.XMLName != (xml.Name{Space: nsDAV, Local: "searchrequest"}) || basic.XMLName.Space != nsDAV {
		return nil, errQuery
	}
	q := &query{limit: maxSearchResults}

	for _, p := range basic.child("select").child("prop").Nodes {
		if !slices.Contains(q.want, p.XMLName) {
			q.want = append(q.want, p.XMLName)
		}
		// The app asks for has-preview in the oc namespace and reads it from the nc one.
		if p.XMLName == (xml.Name{Space: nsOC, Local: "has-preview"}) {
			q.want = append(q.want, xml.Name{Space: nsNC, Local: "has-preview"})
		}
		if len(q.want) > maxPropNames {
			return nil, errTooManyProps
		}
	}

	from := basic.child("from").Nodes
	if len(from) != 1 || from[0].XMLName.Local != "scope" || strings.TrimSpace(from[0].child("depth").Text) != "infinity" {
		return nil, errQuery
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(from[0].child("href").Text), "/files/")
	if !ok {
		return nil, errQuery
	}
	name, folder, _ := strings.Cut(rest, "/")
	if !strings.EqualFold(name, username) {
		return nil, errOtherScope
	}
	if q.folder, ok = cleanPath(folder); !ok {
		return nil, errQuery
	}

	where := basic.child("where").Nodes
	if len(where) != 1 {
		return nil, errQuery
	}
	var err error
	if q.where, err = q.condition(where[0], true); err != nil {
		return nil, err
	}

	// Results come newest first, the only order the apps ask for.
	for _, o := range basic.child("orderby").Nodes {
		by := o.child("prop").Nodes
		if o.XMLName.Local != "order" || len(by) != 1 || by[0].XMLName.Local != "getlastmodified" || o.child("descending").XMLName.Local == "" {
			return nil, errQuery
		}
	}

	for _, l := range basic.child("limit").Nodes {
		v, err := strconv.Atoi(strings.TrimSpace(l.Text))
		switch {
		case err == nil && l.XMLName.Local == "nresults" && v > 0:
			q.limit = min(v, maxSearchResults)
		case err == nil && l.XMLName.Local == "firstresult" && v >= 0 && v <= maxSearchSkip:
			q.skip = v
		default:
			return nil, errQuery
		}
	}
	return q, nil
}

// condition compiles one element of <where>. required: every result has to meet it (it is not inside <or>), which
// favorite and fileid need because they pick where the results are read from.
func (q *query) condition(n xmlNode, required bool) (func(item) bool, error) {
	if q.conditions++; q.conditions > maxConditions || n.XMLName.Space != nsDAV {
		return nil, errQuery
	}
	switch op := n.XMLName.Local; op {
	case "and", "or":
		var all []func(item) bool
		for _, c := range n.Nodes {
			f, err := q.condition(c, required && op == "and")
			if err != nil {
				return nil, err
			}
			all = append(all, f)
		}
		if len(all) == 0 {
			return nil, errQuery
		}
		return func(it item) bool {
			for _, f := range all {
				if f(it) == (op == "or") {
					return op == "or"
				}
			}
			return op == "and"
		}, nil
	case "is-collection":
		return func(it item) bool { return it.isDir }, nil
	}
	props := n.child("prop").Nodes
	if len(props) != 1 {
		return nil, errQuery
	}
	op, prop, literal := n.XMLName.Local, props[0].XMLName.Local, n.child("literal").Text
	switch {
	case op == "like" && prop == "displayname":
		term, ok := strings.CutPrefix(literal, "%")
		if ok {
			term, ok = strings.CutSuffix(term, "%")
		}
		if !ok {
			return nil, errQuery
		}
		term = vfs.SearchForm(term)
		return func(it item) bool { return strings.Contains(vfs.SearchForm(path.Base(it.path)), term) }, nil
	case op == "like" && prop == "getcontenttype":
		kind, prefix := strings.CutSuffix(literal, "%")
		if kind == "" || strings.Contains(kind, "%") || prefix && !strings.HasSuffix(kind, "/") {
			return nil, errQuery
		}
		return func(it item) bool {
			t, _, _ := strings.Cut(contentType(path.Base(it.path)), ";")
			return !it.isDir && (t == kind || prefix && strings.HasPrefix(t, kind))
		}, nil
	case (op == "gt" || op == "lt") && prop == "getlastmodified":
		at, err := strconv.ParseInt(literal, 10, 64) // the gallery sends seconds, "recent" a date
		if err != nil {
			t, terr := time.Parse(time.RFC3339, literal)
			if terr != nil {
				return nil, errQuery
			}
			at = t.Unix()
		}
		if op == "gt" {
			return func(it item) bool { return it.mtime > at }, nil
		}
		return func(it item) bool { return it.mtime < at }, nil
	case op == "eq" && prop == "favorite" && required && literal == "yes":
		q.favorites = true
		return func(item) bool { return true }, nil
	case op == "eq" && prop == "fileid" && required && q.fileID == 0:
		id, err := strconv.ParseInt(literal, 10, 64)
		if err != nil || id <= 0 {
			return nil, errQuery
		}
		q.fileID = id
		return func(item) bool { return true }, nil
	}
	return nil, errQuery
}

func (q *query) keep(p string, mtime int64, isDir bool) bool {
	return p != "" && (q.folder == "" || strings.HasPrefix(p, q.folder+"/")) && q.where(item{p, mtime, isDir})
}

// run finds the results, only among what u can read.
func (h *Handler) run(r *http.Request, u *users.User, q *query) ([]*vfs.Node, error) {
	var nodes []*vfs.Node
	switch {
	case q.fileID != 0:
		n, err := h.FS.StatByID(r.Context(), u, q.fileID)
		if errors.Is(err, files.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if q.favorites {
			ids, err := h.FS.FavoriteIDs(r.Context(), u)
			if err != nil || !ids[q.fileID] {
				return nil, err
			}
		}
		nodes = []*vfs.Node{n}
	case q.favorites:
		var err error
		if nodes, err = h.FS.Favorites(r.Context(), u); err != nil {
			return nil, err
		}
		slices.SortStableFunc(nodes, func(a, b *vfs.Node) int { return int(b.Entry.MTime - a.Entry.MTime) })
	default:
		nodes, _, err := h.FS.Match(r.Context(), u, q.keep, q.skip, q.limit)
		return nodes, err
	}
	nodes = slices.DeleteFunc(nodes, func(n *vfs.Node) bool { return !q.keep(n.ViewPath, n.Entry.MTime, n.Entry.IsDir) })
	nodes = nodes[min(q.skip, len(nodes)):]
	return nodes[:min(q.limit, len(nodes))], nil
}

func (h *Handler) search(w http.ResponseWriter, r *http.Request, u *users.User) {
	var body xmlNode
	if err := xml.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, "bad SEARCH body", http.StatusBadRequest)
		return
	}
	q, err := parseSearch(body, u.Username)
	if errors.Is(err, errOtherScope) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	nodes, err := h.run(r, u, q)
	if err != nil {
		fail(w, r, err)
		return
	}
	all, ok := h.nodeProps(w, r, u, nodes)
	if !ok {
		return
	}
	prefix := public(r.Context(), filesPrefix+u.Username)
	m := newMultistatus(w)
	for _, n := range nodes {
		m.add(h.href(prefix, n.ViewPath, n.Entry.IsDir), all(n), q.want)
	}
	m.send()
}
