package dav

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"ncclone/internal/users"
)

var chunkTracer = otel.Tracer("ncclone/dav")

// Chunked upload v2: MKCOL uploads/{user}/{id}; PUT …/{id}/{n}; MOVE …/{id}/.file → final path; DELETE aborts.
// Chunks are staged on local disk under UploadDir/{userID}/{id}.
// shortcut: staging is node-local; multi-node deployments need UploadDir on shared storage.

func (h *Handler) uploads(w http.ResponseWriter, r *http.Request, u *users.User) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, uploadsPrefix), "/")
	if !strings.EqualFold(name, u.Username) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	rest, ok := cleanPath(rest)
	segs := strings.Split(rest, "/")
	if !ok || rest == "" || len(segs) > 2 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	dir := filepath.Join(h.UploadDir, strconv.FormatInt(u.ID, 10), segs[0])
	prefix := uploadsPrefix + u.Username + "/" + segs[0]

	if len(segs) == 1 {
		switch r.Method {
		case "MKCOL":
			if _, err := os.Stat(dir); err == nil {
				http.Error(w, "exists", http.StatusMethodNotAllowed)
				return
			}
			if ents, _ := os.ReadDir(filepath.Dir(dir)); len(ents) >= maxUploadDirs {
				http.Error(w, "too many uploads in progress", http.StatusInsufficientStorage)
				return
			}
			if err := os.MkdirAll(dir, 0o750); err != nil {
				fail(w, r, err)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			os.RemoveAll(dir)
			h.forgetStaged(filepath.Dir(dir))
			w.WriteHeader(http.StatusNoContent)
		case "PROPFIND":
			h.listChunks(w, r, dir, public(r.Context(), prefix))
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	chunk := segs[1]
	if _, err := os.Stat(dir); err != nil {
		http.Error(w, "upload not found", http.StatusNotFound)
		return
	}
	switch {
	case r.Method == http.MethodPut && !strings.HasPrefix(chunk, "."):
		// Caps stop an authenticated user filling the disk with staged chunks (assembly later copies them into storage).
		// The room is reserved before the body is read, so parallel PUTs cannot all pass the same snapshot.
		key := filepath.Dir(dir)
		staged, count := h.stagedUsage(key)
		if count >= maxStagedFiles { // the file count is capped too, so the staging tree stays bounded
			http.Error(w, "upload staging limit reached", http.StatusInsufficientStorage)
			return
		}
		release, reserve, ok := h.reserveStaged(key, staged, r.ContentLength)
		if !ok {
			http.Error(w, "upload staging limit reached", http.StatusInsufficientStorage)
			return
		}
		defer release()
		tmp, err := os.CreateTemp(dir, ".part-*")
		if err != nil {
			fail(w, r, err)
			return
		}
		_, bodySpan := chunkTracer.Start(r.Context(), "dav.upload.chunk.body")
		n, err := io.Copy(tmp, io.LimitReader(r.Body, reserve+1))
		bodySpan.SetAttributes(attribute.Int64("bytes", n))
		bodySpan.End()
		if err == nil && n > reserve {
			err = errStagingLimit
		}
		if err == nil && r.ContentLength >= 0 && n != r.ContentLength {
			err = io.ErrUnexpectedEOF
		}
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			if err = os.Rename(tmp.Name(), filepath.Join(dir, chunk)); err == nil {
				h.noteStaged(key, n)
			}
		}
		if err != nil {
			os.Remove(tmp.Name())
			if err == errStagingLimit {
				http.Error(w, "upload staging limit reached", http.StatusInsufficientStorage)
				return
			}
			fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusCreated)
	case r.Method == "MOVE" && chunk == ".file":
		h.assemble(w, r, u, dir)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// chunks returns the chunk files in assembly order: numeric when all names are numbers, else by name.
func chunks(dir string) ([]fs.DirEntry, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []fs.DirEntry
	numeric := true
	for _, e := range ents {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if _, err := strconv.ParseUint(e.Name(), 10, 64); err != nil {
			numeric = false
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if numeric {
			a, _ := strconv.ParseUint(out[i].Name(), 10, 64)
			b, _ := strconv.ParseUint(out[j].Name(), 10, 64)
			return a < b
		}
		return out[i].Name() < out[j].Name()
	})
	return out, nil
}

// contiguous reports whether the sorted chunks are numbers that follow each other without a gap.
func contiguous(list []fs.DirEntry) bool {
	for i, c := range list {
		n, err := strconv.ParseUint(c.Name(), 10, 64)
		if err != nil {
			return false
		}
		if p, _ := strconv.ParseUint(list[0].Name(), 10, 64); n != p+uint64(i) {
			return false
		}
	}
	return len(list) > 0
}

type chunkReader struct {
	dir    string
	chunks []fs.FileInfo // as they were when assembly began
	next   int
	file   *os.File
}

var errChunkChanged = errors.New("a chunk changed while the file was assembled")

func (r *chunkReader) Read(p []byte) (int, error) {
	for {
		if r.file == nil {
			if r.next == len(r.chunks) {
				return 0, io.EOF
			}
			was := r.chunks[r.next]
			f, err := os.Open(filepath.Join(r.dir, was.Name()))
			if err != nil {
				return 0, err
			}
			// A chunk uploaded again replaces the file, and the second read must not store bytes the first did not check.
			now, err := f.Stat()
			if err == nil && (!os.SameFile(was, now) || now.Size() != was.Size() || !now.ModTime().Equal(was.ModTime())) {
				err = errChunkChanged
			}
			if err != nil {
				f.Close()
				return 0, err
			}
			r.file = f
			r.next++
		}
		n, err := r.file.Read(p)
		if err != io.EOF {
			return n, err
		}
		if err := r.Close(); err != nil {
			return n, err
		}
		if n > 0 {
			return n, nil
		}
	}
}

// Seek only goes back to the start, which is all vfs.Put needs to read the chunks a second time.
func (r *chunkReader) Seek(offset int64, whence int) (int64, error) {
	if offset != 0 || whence != io.SeekStart {
		return 0, errors.New("chunk reader can only seek to the start")
	}
	r.next = 0
	return 0, r.Close()
}

func (r *chunkReader) Close() error {
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	return err
}

func (h *Handler) assemble(w http.ResponseWriter, r *http.Request, u *users.User, dir string) {
	dst, ok := h.destination(r, u)
	if !ok {
		http.Error(w, "bad destination", http.StatusBadRequest)
		return
	}
	if !h.writable(w, r, u, dst) {
		return
	}
	list, err := chunks(dir)
	if err != nil {
		fail(w, r, err)
		return
	}
	ranged := len(list) > 0 && strings.Contains(list[0].Name(), "-")
	if !ranged && !contiguous(list) {
		http.Error(w, "chunks are missing or not numbered consecutively", http.StatusBadRequest)
		return
	}
	var total int64
	infos := make([]fs.FileInfo, 0, len(list))
	for _, c := range list {
		fi, err := c.Info()
		if err != nil {
			fail(w, r, err)
			return
		}
		// rclone names chunks by zero-padded inclusive byte ranges.
		if ranged && (fi.Size() == 0 || c.Name() != fmt.Sprintf("%015d-%015d", total, total+fi.Size()-1)) {
			http.Error(w, "chunk range does not match staged bytes", http.StatusBadRequest)
			return
		}
		total += fi.Size()
		infos = append(infos, fi)
	}
	if want := r.Header.Get("OC-Total-Length"); want != "" && want != strconv.FormatInt(total, 10) {
		http.Error(w, "assembled size does not match OC-Total-Length", http.StatusBadRequest)
		return
	}
	body := &chunkReader{dir: dir, chunks: infos}
	defer body.Close()
	if h.store(w, r, u, dst, body, total) {
		body.Close() // Windows can't delete open files
		os.RemoveAll(dir)
		h.forgetStaged(filepath.Dir(dir))
	}
}

func xmlName(ns, local string) xml.Name { return xml.Name{Space: ns, Local: local} }

func (h *Handler) listChunks(w http.ResponseWriter, r *http.Request, dir, prefix string) {
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	d, ok := depth(w, r)
	if !ok {
		return
	}
	want, err := parsePropfind(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad PROPFIND body", http.StatusBadRequest)
		return
	}
	stat := func(fi fs.FileInfo, dir bool) []prop {
		ps := []prop{
			{xmlName(nsDAV, "getlastmodified"), fi.ModTime().UTC().Format(http.TimeFormat)},
			{xmlName(nsDAV, "getetag"), escape(quote(strconv.FormatInt(fi.ModTime().UnixNano(), 36)))},
		}
		if dir {
			return append(ps, prop{xmlName(nsDAV, "resourcetype"), "<d:collection/>"})
		}
		return append(ps, prop{xmlName(nsDAV, "resourcetype"), ""},
			prop{xmlName(nsDAV, "getcontentlength"), strconv.FormatInt(fi.Size(), 10)})
	}
	m := newMultistatus(w)
	m.add(h.BasePath+prefix+"/", stat(fi, true), want)
	if d == 1 {
		list, err := chunks(dir)
		if err != nil {
			fail(w, r, err)
			return
		}
		for _, c := range list {
			if cfi, err := c.Info(); err == nil {
				m.add(h.BasePath+prefix+"/"+c.Name(), stat(cfi, false), want)
			}
		}
	}
	m.send()
}

// SweepUploads removes staged uploads untouched for longer than maxAge.
func SweepUploads(uploadDir string, maxAge time.Duration) {
	users, _ := os.ReadDir(uploadDir)
	for _, u := range users {
		if !u.IsDir() { // a spool file (put-*) left behind by a crash
			if fi, err := u.Info(); err == nil && strings.HasPrefix(u.Name(), "put-") && time.Since(fi.ModTime()) > maxAge {
				os.Remove(filepath.Join(uploadDir, u.Name()))
			}
			continue
		}
		ups, _ := os.ReadDir(filepath.Join(uploadDir, u.Name()))
		for _, up := range ups {
			if fi, err := up.Info(); err == nil && time.Since(fi.ModTime()) > maxAge {
				os.RemoveAll(filepath.Join(uploadDir, u.Name(), up.Name()))
			}
		}
	}
}

// Defaults for the config options uploads.max_chunk_mb and uploads.max_staged_mb. All chunks of an upload stay
// staged until the closing MOVE, so max_staged_mb is also the largest file that can be uploaded in chunks.
const (
	defaultMaxChunk  = 1 << 30  // Nextcloud allows 5 GiB; clients default to ~10-100 MiB
	defaultMaxStaged = 20 << 30 // all unfinished uploads of one user together
)

func (h *Handler) maxChunk() int64 {
	if h.MaxChunk > 0 {
		return h.MaxChunk
	}
	return defaultMaxChunk
}

func (h *Handler) maxStaged() int64 {
	if h.MaxStaged > 0 {
		return h.MaxStaged
	}
	return defaultMaxStaged
}

var errStagingLimit = errors.New("upload staging limit reached")

// reserveStaged holds length bytes of the user's staging cap until release is called, or min(maxChunk, room) when the
// length is unknown (negative). staged is what is on disk under key. Bytes held by other PUTs in flight count too,
// because a snapshot of the disk alone lets parallel PUTs each pass the same room. Quota is left to the closing MOVE:
// only then is it certain which storage the file goes to.
func (h *Handler) reserveStaged(key string, staged, length int64) (release func(), n int64, ok bool) {
	h.stagedMu.Lock()
	defer h.stagedMu.Unlock()
	room := h.maxStaged() - staged - h.stagedHeld[key]
	if room <= 0 || length > min(h.maxChunk(), room) {
		return nil, 0, false
	}
	if n = length; n < 0 {
		n = min(h.maxChunk(), room)
	}
	if h.stagedHeld == nil {
		h.stagedHeld = map[string]int64{}
	}
	h.stagedHeld[key] += n
	return func() {
		h.stagedMu.Lock()
		defer h.stagedMu.Unlock()
		if h.stagedHeld[key] -= n; h.stagedHeld[key] <= 0 {
			delete(h.stagedHeld, key)
		}
	}, n, true
}

// Caps on the staging tree of one user: its folders and its files. A PUT walks the tree, so these bound that walk.
const (
	maxUploadDirs  = 1000
	maxStagedFiles = 10000
	stagedTTL      = time.Minute // a walk of a big staging tree costs one stat per chunk
)

type stagedUsage struct {
	bytes int64
	files int
	at    time.Time
}

// stagedUsage returns the bytes and files staged under key. The tree is walked when the figures are missing, older
// than stagedTTL, or forgotten after an upload ends (forgetStaged). Chunks that land in between are added by
// noteStaged, so the figures never fall below the disk.
// shortcut: sweeps remove old staging without telling the cache, so the figures run high for up to stagedTTL; that
// only refuses early. Walk once per upload if the staging tree ever grows past the caps.
func (h *Handler) stagedUsage(key string) (int64, int) {
	h.stagedMu.Lock()
	u, ok := h.stagedUse[key]
	h.stagedMu.Unlock()
	if !ok || time.Since(u.at) > stagedTTL {
		// The walk does disk I/O, so it runs without the lock that every user's chunk PUT waits on.
		n, files := dirUsage(key)
		u = stagedUsage{bytes: n, files: files, at: time.Now()}
		h.stagedMu.Lock()
		if h.stagedUse == nil {
			h.stagedUse = map[string]stagedUsage{}
		}
		h.stagedUse[key] = u
		h.stagedMu.Unlock()
	}
	return u.bytes, u.files
}

// noteStaged adds a chunk of n bytes that just landed under key to the cached figures.
func (h *Handler) noteStaged(key string, n int64) {
	h.stagedMu.Lock()
	defer h.stagedMu.Unlock()
	if u, ok := h.stagedUse[key]; ok {
		u.bytes += n
		u.files++
		h.stagedUse[key] = u
	}
}

// forgetStaged drops the cached figures of key, so the next PUT walks the tree again.
func (h *Handler) forgetStaged(key string) {
	h.stagedMu.Lock()
	defer h.stagedMu.Unlock()
	delete(h.stagedUse, key)
}

// dirUsage returns the bytes and the number of files under root.
func dirUsage(root string) (n int64, files int) {
	filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files++
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n, files
}
