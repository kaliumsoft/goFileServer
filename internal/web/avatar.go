package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ncclone/internal/users"
)

const (
	avatarMaxBytes = 5 << 20
	// AvatarBodyLimit is the request limit of the upload: the file plus the multipart framing.
	AvatarBodyLimit = avatarMaxBytes + 64<<10
	avatarSide      = 512
	gravatarTTL     = 24 * time.Hour
	gravatarRetry   = time.Hour // after a failed request
)

// GravatarClient makes the only requests to gravatar.com. It follows no redirects. Tests replace its Transport.
var GravatarClient = &http.Client{
	Timeout:       5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (h *Handler) registerAvatars(mux *http.ServeMux) {
	get := h.Auth.Require(http.HandlerFunc(h.avatar))
	mux.Handle("GET /avatar/{user}/{size}", get)
	mux.Handle("GET /index.php/avatar/{user}/{size}", get)
	mux.Handle("GET /remote.php/dav/avatars/{user}/{size}", get) // {size}.png
	mux.HandleFunc("POST /account/avatar", h.avatarUpload)
	mux.HandleFunc("POST /account/avatar/remove", h.avatarRemove)
	mux.HandleFunc("POST /account/avatar/gravatar", h.avatarGravatar)
}

// avatarBytes decodes an image, crops the middle square and encodes it anew, so uploaded bytes are never served.
// shortcut: EXIF rotation is not applied, as for thumbnails; read the orientation tag if photos come out sideways.
func avatarBytes(ctx context.Context, raw []byte) ([]byte, error) {
	select {
	case decodeSlots <- struct{}{}:
		defer func() { <-decodeSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > thumbMaxPixels/cfg.Height {
		return nil, errors.New("image dimensions too large")
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	at := image.Pt(b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2)
	if s, ok := src.(interface {
		SubImage(image.Rectangle) image.Image
	}); ok {
		src = s.SubImage(image.Rectangle{Min: at, Max: at.Add(image.Pt(side, side))})
	}
	var buf bytes.Buffer
	err = png.Encode(&buf, shrink(src, avatarSide))
	return buf.Bytes(), err
}

// avatar serves a user's picture: what Nextcloud clients ask for, and what the web pages show.
func (h *Handler) avatar(w http.ResponseWriter, r *http.Request) {
	want, err := strconv.Atoi(strings.TrimSuffix(r.PathValue("size"), ".png"))
	if err != nil || want <= 0 {
		http.NotFound(w, r)
		return
	}
	size := avatarSide
	for _, s := range []int{32, 64, 128} {
		if want <= s {
			size = s
			break
		}
	}
	u, err := h.Auth.Users.ByName(r.Context(), r.PathValue("user"))
	if errors.Is(err, users.ErrNotFound) || err == nil && u.Disabled {
		http.NotFound(w, r)
		return
	}
	var a users.Avatar
	if err == nil {
		a, err = h.Auth.Users.Avatar(r.Context(), u.ID)
	}
	if err != nil {
		slog.WarnContext(r.Context(), "avatar", "err", err)
		http.Error(w, "could not load avatar", http.StatusInternalServerError)
		return
	}
	pic := a.Picture
	if len(pic) == 0 && a.Gravatar && u.Email != "" {
		pic = h.gravatar(r.Context(), u, a)
	}
	if len(pic) == 0 {
		http.NotFound(w, r)
		return
	}
	sum := sha256.Sum256(pic)
	tag := hex.EncodeToString(sum[:16]) + "-" + strconv.Itoa(size)
	w.Header().Set("ETag", `"`+tag+`"`)
	w.Header().Set("Cache-Control", "private, no-cache")
	// The Android app sends the tag back without its quotes.
	if strings.Trim(r.Header.Get("If-None-Match"), `"`) == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if size < avatarSide {
		src, err := png.Decode(bytes.NewReader(pic))
		var buf bytes.Buffer
		if err == nil {
			err = png.Encode(&buf, shrink(src, size))
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
		pic = buf.Bytes()
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(pic)
}

// gravatar returns the Gravatar picture for u's email, from the cache or gravatar.com; nil when there is none.
func (h *Handler) gravatar(ctx context.Context, u *users.User, a users.Avatar) []byte {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(u.Email))))
	hash := hex.EncodeToString(sum[:])
	var old []byte
	if a.GravatarHash == hash {
		if time.Since(time.Unix(a.GravatarAt, 0)) < gravatarTTL {
			return a.GravatarPicture
		}
		old = a.GravatarPicture
	}
	v, _, _ := h.thumbFlight.Do(fmt.Sprintf("gravatar:%d:%s", u.ID, hash), func() (any, error) {
		ctx := context.WithoutCancel(ctx) // others wait for this answer; the client's timeout ends it
		pic, err := fetchGravatar(ctx, hash)
		at := time.Now()
		if err != nil {
			slog.WarnContext(ctx, "gravatar", "err", err)
			pic, at = old, at.Add(gravatarRetry-gravatarTTL)
		}
		if err := h.Auth.Users.CacheGravatar(ctx, u.ID, hash, pic, at.Unix()); err != nil {
			slog.WarnContext(ctx, "gravatar cache", "err", err)
		}
		return pic, nil
	})
	pic, _ := v.([]byte)
	return pic
}

// fetchGravatar asks gravatar.com; nil without an error means it has no picture for the hash.
func fetchGravatar(ctx context.Context, hash string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://gravatar.com/avatar/"+hash+"?s="+strconv.Itoa(avatarSide)+"&d=404", nil)
	if err != nil {
		return nil, err
	}
	res, err := GravatarClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gravatar answered %s", res.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, avatarMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > avatarMaxBytes {
		return nil, errors.New("gravatar picture too large")
	}
	return avatarBytes(ctx, raw)
}

func (h *Handler) avatarUpload(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	const tooLarge = "That file is too large. The limit is 5 MB."
	f, head, err := r.FormFile("picture")
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			h.renderAccount(w, r, id, tooLarge, false, http.StatusRequestEntityTooLarge)
			return
		}
		h.renderAccount(w, r, id, "Choose a picture to upload.", false, http.StatusBadRequest)
		return
	}
	defer f.Close()
	if head.Size > avatarMaxBytes {
		h.renderAccount(w, r, id, tooLarge, false, http.StatusRequestEntityTooLarge)
		return
	}
	raw, err := io.ReadAll(f)
	var pic []byte
	if err == nil {
		pic, err = avatarBytes(r.Context(), raw)
	}
	if err != nil {
		h.renderAccount(w, r, id, "Use a PNG, JPEG or GIF picture of up to 12 megapixels.", false, http.StatusBadRequest)
		return
	}
	if err := h.Auth.Users.SetPicture(r.Context(), id.User.ID, pic); err != nil {
		h.renderAccount(w, r, id, "Could not save the picture.", false, http.StatusInternalServerError)
		return
	}
	h.renderAccount(w, r, id, "Picture saved.", true, http.StatusOK)
}

func (h *Handler) avatarRemove(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := h.Auth.Users.SetPicture(r.Context(), id.User.ID, nil); err != nil {
		h.renderAccount(w, r, id, "Could not remove the picture.", false, http.StatusInternalServerError)
		return
	}
	h.renderAccount(w, r, id, "Picture removed.", true, http.StatusOK)
}

func (h *Handler) avatarGravatar(w http.ResponseWriter, r *http.Request) {
	id := h.session(r)
	if id == nil || !h.Auth.SameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	on := r.PostFormValue("gravatar") != ""
	if on && id.User.Email == "" {
		h.renderAccount(w, r, id, "Add an email to your profile to use Gravatar.", false, http.StatusBadRequest)
		return
	}
	if err := h.Auth.Users.SetGravatar(r.Context(), id.User.ID, on); err != nil {
		h.renderAccount(w, r, id, "Could not save the Gravatar setting.", false, http.StatusInternalServerError)
		return
	}
	h.renderAccount(w, r, id, "Gravatar setting saved.", true, http.StatusOK)
}
