// Package logs gives every log line a type (app, access, error or auth) and links lines to the request they belong to.
package logs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"strings"
)

// The types a line can have. Access and Auth are set by the caller; every other line is Error from level ERROR up, else App.
const (
	App    = "app"
	Access = "access"
	Error  = "error"
	Auth   = "auth"
)

// Types lists every type, in the order used in documentation and error messages.
var Types = []string{App, Access, Error, Auth}

type typeKey struct{}
type requestKey struct{}

// Request identifies the HTTP request that log lines belong to.
type Request struct {
	ID, IP string
	User   string // set by SetUser once the request is authenticated
}

// maxField bounds what a client can write to the log in one field, such as a user name or a path.
const maxField = 1024

// Clip shortens client input for a log field.
func Clip(s string) string {
	if len(s) > maxField {
		return strings.ToValidUTF8(s[:maxField], "") + "..."
	}
	return s
}

// WithRequest starts a request with a new ID. Lines logged with the returned context carry that ID.
func WithRequest(ctx context.Context, ip string) (context.Context, *Request) {
	b := make([]byte, 8)
	rand.Read(b)
	r := &Request{ID: hex.EncodeToString(b), IP: Clip(ip)}
	return context.WithValue(ctx, requestKey{}, r), r
}

// FromContext returns the request of ctx, or nil.
func FromContext(ctx context.Context) *Request {
	r, _ := ctx.Value(requestKey{}).(*Request)
	return r
}

// SetUser records who made the request, for its access line.
func SetUser(ctx context.Context, name string) {
	if r := FromContext(ctx); r != nil {
		r.User = name
	}
}

// Log writes one line of the given type.
func Log(ctx context.Context, typ string, level slog.Level, msg string, args ...any) {
	slog.Log(context.WithValue(ctx, typeKey{}, typ), level, msg, args...)
}

// AuthEvent writes one auth line with the client address. user can be a name nobody has, typed at sign-in.
func AuthEvent(ctx context.Context, level slog.Level, msg, user string, args ...any) {
	var a []any
	if r := FromContext(ctx); r != nil {
		a = append(a, "ip", r.IP)
		if user == "" {
			user = r.User
		}
	}
	if user != "" {
		a = append(a, "user", Clip(user))
	}
	Log(ctx, Auth, level, msg, append(a, args...)...)
}

// Actor is the fields that say who did something: the client address and user of the request, or "system" without one.
func Actor(ctx context.Context) []any {
	if r := FromContext(ctx); r != nil {
		return []any{"ip", r.IP, "user", Clip(r.User)}
	}
	return []any{"user", "system"}
}

// TypeOf returns the type of a line logged with ctx at level.
func TypeOf(ctx context.Context, level slog.Level) string {
	if t, ok := ctx.Value(typeKey{}).(string); ok {
		return t
	}
	if level >= slog.LevelError {
		return Error
	}
	return App
}

// Handler sends each line to the handler of its type. A type without a handler is dropped.
type Handler map[string]slog.Handler

func (h Handler) Enabled(ctx context.Context, level slog.Level) bool {
	t := h[TypeOf(ctx, level)]
	return t != nil && t.Enabled(ctx, level)
}

func (h Handler) Handle(ctx context.Context, rec slog.Record) error {
	t := h[TypeOf(ctx, rec.Level)]
	if t == nil {
		return nil
	}
	if r := FromContext(ctx); r != nil {
		withID := slog.NewRecord(rec.Time, rec.Level, rec.Message, rec.PC)
		withID.AddAttrs(slog.String("req", r.ID))
		rec.Attrs(func(a slog.Attr) bool { withID.AddAttrs(a); return true })
		rec = withID
	}
	return t.Handle(ctx, rec)
}

func (h Handler) each(f func(slog.Handler) slog.Handler) slog.Handler {
	out := make(Handler, len(h))
	for k, t := range h {
		out[k] = f(t)
	}
	return out
}

func (h Handler) WithAttrs(as []slog.Attr) slog.Handler {
	return h.each(func(t slog.Handler) slog.Handler { return t.WithAttrs(as) })
}

func (h Handler) WithGroup(name string) slog.Handler {
	return h.each(func(t slog.Handler) slog.Handler { return t.WithGroup(name) })
}
