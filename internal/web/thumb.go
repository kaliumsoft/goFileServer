package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // decoders for DecodeConfig/Decode
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"ncclone/internal/config"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	thumbSize      = 96
	thumbMaxBytes  = 20 << 20
	thumbMaxPixels = 12_000_000 // decoding is O(pixels) in memory and time; bigger images just show the generic icon
	// thumbBuildTimeout ends a build, including the wait for a slot, so a hung backend cannot hold a read slot for ever.
	thumbBuildTimeout = 2 * time.Minute
)

// decodeSlots limits parallel decodes: each holds the whole decoded image in memory (up to ~50 MB).
var decodeSlots = make(chan struct{}, 2)

// readSlots limit the source files held in memory at once (each up to thumbMaxBytes). A read takes a slot before
// the backend is opened, so a hung backend can hold read slots but never the decode slots.
var readSlots = make(chan struct{}, 4)

// thumbFile is the cache file of a version of a file. The key is the file id and ETag, not the path, so a move keeps
// the thumbnail and an edit makes a new one. Callers check read access before using it.
func (h *Handler) thumbFile(sid, id int64, etag string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d/%d/%s", sid, id, etag)))
	k := hex.EncodeToString(sum[:])
	return filepath.Join(h.Files.DataDir, "cache", "thumbs", k[:2], k[2:]+".jpg")
}

// SweepThumbs deletes cached thumbnails not used for the given time.
func SweepThumbs(dataDir string, age time.Duration) {
	filepath.WalkDir(filepath.Join(dataDir, "cache", "thumbs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil && time.Since(fi.ModTime()) > age {
				os.Remove(p)
			}
		}
		return nil
	})
}

func (h *Handler) registerThumbs(mux *http.ServeMux) { mux.HandleFunc("GET /thumb", h.thumb) }

// thumb serves a small JPEG of a png, jpg or gif the user can read. It is made once and kept in the data dir
// (thumbFile); the browser also caches it (ETag + max-age). WebP, HEIC and SVG are not decoded.
func (h *Handler) thumb(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	p := strings.Trim(r.URL.Query().Get("path"), "/")
	switch strings.ToLower(path.Ext(p)) {
	case ".png", ".jpg", ".jpeg", ".gif":
	default:
		http.NotFound(w, r)
		return
	}
	n, err := h.FS.Stat(r.Context(), id.User, p)
	if err != nil || n.Entry.IsDir || n.Entry.Size > thumbMaxBytes {
		http.NotFound(w, r)
		return
	}
	etag := `"t` + n.Entry.ETag + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	cache := h.thumbFile(n.Entry.StorageID, n.Entry.ID, n.Entry.ETag)
	var prior *thumbFail
	jpg, err := os.ReadFile(cache)
	if err == nil {
		if fi, e := os.Stat(cache); e == nil && time.Since(fi.ModTime()) > 24*time.Hour {
			os.Chtimes(cache, time.Time{}, time.Now()) // keeps a used thumbnail out of SweepThumbs; once a day is enough
		}
		if f, ok := parseFail(jpg); ok {
			if f.bad || time.Since(f.last) < h.thumbRetryAfter() {
				http.NotFound(w, r)
				return
			}
			prior, err = &f, os.ErrNotExist // time to try again
		}
	}
	if err != nil {
		// One decode per file at a time: users opening the same new folder share the result.
		v, ferr, _ := h.thumbFlight.Do(cache, func() (any, error) {
			// Other visitors wait for this build, so it must not end when the first one leaves.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), thumbBuildTimeout)
			defer cancel()
			return h.makeThumb(ctx, n.Entry.StorageID, n.Entry.Path, cache, prior)
		})
		jpg, err = nil, ferr
		if err == nil {
			jpg = v.([]byte)
		}
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(jpg)
}

// makeThumb decodes the image, shrinks it and saves the JPEG at cache (best effort) while returning it.
func (h *Handler) makeThumb(ctx context.Context, sid int64, p, cache string, prior *thumbFail) ([]byte, error) {
	raw, err := func() ([]byte, error) {
		select {
		case readSlots <- struct{}{}:
			defer func() { <-readSlots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		f, err := h.Files.Open(ctx, sid, p)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, thumbMaxBytes+1))
	}()
	if err != nil {
		return nil, err
	}
	select {
	case decodeSlots <- struct{}{}:
		defer func() { <-decodeSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > thumbMaxPixels || len(raw) > thumbMaxBytes {
		return nil, h.recordFail(cache, prior)
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, h.recordFail(cache, prior)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, shrink(src, thumbSize), &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	saveThumb(cache, buf.Bytes())
	return buf.Bytes(), nil
}

var errNoThumb = errors.New("no thumbnail for this file")

// A file that can't be thumbnailed leaves a marker in its cache slot instead of a JPEG: "F<first>,<last>" (unix seconds
// of the first and the latest failed attempt) or "B". It is retried once the last attempt is thumbRetryAfter() old.
// An attempt that fails thumbGiveUpAfter() after the first one makes it "B": bad for good (until the file changes, which
// changes the cache key).
const (
	defaultThumbRetryAfter  = config.DefaultThumbRetryHours * time.Hour
	defaultThumbGiveUpAfter = config.DefaultThumbGiveUpHours * time.Hour
)

func (h *Handler) thumbRetryAfter() time.Duration {
	if h.ThumbRetryAfter > 0 {
		return h.ThumbRetryAfter
	}
	return defaultThumbRetryAfter
}

func (h *Handler) thumbGiveUpAfter() time.Duration {
	if h.ThumbGiveUpAfter > 0 {
		return h.ThumbGiveUpAfter
	}
	return defaultThumbGiveUpAfter
}

type thumbFail struct {
	first, last time.Time
	bad         bool
}

func parseFail(b []byte) (f thumbFail, ok bool) {
	if string(b) == "B" {
		return thumbFail{bad: true}, true
	}
	var first, last int64
	if n, _ := fmt.Sscanf(string(b), "F%d,%d", &first, &last); n != 2 {
		return f, false
	}
	return thumbFail{first: time.Unix(first, 0), last: time.Unix(last, 0)}, true
}

// recordFail notes a failed attempt in the cache slot and returns errNoThumb.
func (h *Handler) recordFail(cache string, prior *thumbFail) error {
	now := time.Now()
	first := now
	if prior != nil {
		first = prior.first
	}
	if now.Sub(first) >= h.thumbGiveUpAfter() {
		saveThumb(cache, []byte("B"))
	} else {
		saveThumb(cache, []byte(fmt.Sprintf("F%d,%d", first.Unix(), now.Unix())))
	}
	return errNoThumb
}

// saveThumb writes the cache file atomically, best effort.
func saveThumb(cache string, b []byte) {
	if os.MkdirAll(filepath.Dir(cache), 0o750) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(cache), "tmp-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(b)
	if tmp.Close(); werr != nil || os.Rename(tmp.Name(), cache) != nil {
		os.Remove(tmp.Name())
	}
}

// shrink scales src so its longer side is at most max, averaging the source pixels under each target pixel,
// and flattens transparency onto white (JPEG has no alpha).
func shrink(src image.Image, max int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	tw, th := w, h
	if w >= h && w > max {
		tw, th = max, max*h/w
	} else if h > w && h > max {
		tw, th = max*w/h, max
	}
	tw, th = maxInt(tw, 1), maxInt(th, 1)
	flat := image.NewRGBA(image.Rect(0, 0, tw, th))
	draw.Draw(flat, flat.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	for y := 0; y < th; y++ {
		y0, y1 := y*h/th, maxInt((y+1)*h/th, y*h/th+1)
		for x := 0; x < tw; x++ {
			x0, x1 := x*w/tw, maxInt((x+1)*w/tw, x*w/tw+1)
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					pr, pg, pb, pa := src.At(b.Min.X+sx, b.Min.Y+sy).RGBA()
					r, g, bl, a, n = r+uint64(pr), g+uint64(pg), bl+uint64(pb), a+uint64(pa), n+1
				}
			}
			// premultiplied averages composited over white
			wa := 0xffff - a/n
			flat.SetRGBA(x, y, color.RGBA{uint8((r/n + wa) >> 8), uint8((g/n + wa) >> 8), uint8((bl/n + wa) >> 8), 255})
		}
	}
	return flat
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
