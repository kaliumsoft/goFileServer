package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

type gateKey struct{}

// SessionGate answers 503 when a browser session cannot be checked, so a store error never looks like a sign-out.
// The identity it finds is reused by later Authenticate calls on the same request.
func (a *Auth) SessionGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject misconfigured proxies before their shared address reaches any throttle.
		if len(r.Header.Values("X-Forwarded-For")) > 0 || r.Header.Get("Forwarded") != "" ||
			r.Header.Get("X-Real-IP") != "" || r.Header.Get("X-Forwarded-Proto") != "" {
			if _, ok := a.clientIP(r); !ok {
				http.Error(w, "forwarded requests require a trusted proxy and X-Forwarded-For", http.StatusBadRequest)
				return
			}
		}
		if _, err := r.Cookie(cookieName); err != nil || r.Header.Get("Authorization") != "" {
			next.ServeHTTP(w, r)
			return
		}
		id, err := a.Authenticate(r)
		if errors.Is(err, ErrUnavailable) {
			http.Error(w, "Temporarily unavailable, try again shortly. You are still signed in.", http.StatusServiceUnavailable)
			return
		}
		if err == nil {
			r = r.WithContext(context.WithValue(r.Context(), gateKey{}, id))
		}
		next.ServeHTTP(w, r)
	})
}

// checkFailed logs why a sign-in or session check could not be answered, and returns ErrUnavailable.
// A cancelled request shows here with how long it had been waiting.
func (a *Auth) checkFailed(r *http.Request, what string, start time.Time, err error) error {
	slog.Warn(what+" check failed", "err", err, "cause", context.Cause(r.Context()), "after", time.Since(start),
		"method", r.Method, "ip", a.ClientIP(r))
	return ErrUnavailable
}
