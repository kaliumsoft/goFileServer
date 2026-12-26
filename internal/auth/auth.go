// Package auth authenticates requests: HTTP Basic (app or account password) for clients,
// session cookies for the browser.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ncclone/internal/kv"
	"ncclone/internal/logs"
	"ncclone/internal/users"
)

const (
	cookieName  = "ncc_session"
	sessionTTL  = 14 * 24 * time.Hour
	failWindow  = 15 * time.Minute
	maxFailures = 30
)

var (
	ErrNoAuth      = errors.New("not authenticated")
	ErrThrottled   = errors.New("too many failed logins")
	ErrUnavailable = errors.New("login temporarily unavailable")
)

type Auth struct {
	Users          *users.Service
	KV             *kv.Store
	BaseURL        string
	Secure         bool           // set the cookie Secure flag
	TrustedProxies []netip.Prefix // X-Forwarded-For is only read from these
}

type ctxKey struct{}

// Identity is the authenticated principal of a request.
type Identity struct {
	User        *users.User
	AppPassword string // set when authenticated by app password (allows revoking it)
	Cookie      bool
}

func From(ctx context.Context) *Identity {
	id, _ := ctx.Value(ctxKey{}).(*Identity)
	return id
}

func With(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// ClientIP returns the address a client is counted under: one IPv6 network counts as one client.
func (a *Auth) ClientIP(r *http.Request) string {
	addr := a.ClientAddr(r)
	if ip, err := netip.ParseAddr(addr); err == nil {
		return ipKey(ip)
	}
	return addr
}

// ClientAddr returns the full address of the client, for logs. X-Forwarded-For is read only from trusted proxies.
func (a *Auth) ClientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	if !a.trusted(ip) {
		return ip.Unmap().String()
	}
	// Each proxy appends the address it received from, so the list runs client first. Walk it from the right, past
	// trusted proxies: the first other address is the client. Stop at anything unparsable. Proxies may send one
	// header line per hop instead of one comma-joined line, so read every line.
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	client := ip
	for i := len(hops) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		client = addr
		if !a.trusted(addr) {
			break
		}
	}
	return client.Unmap().String()
}

func (a *Auth) trusted(ip netip.Addr) bool {
	for _, p := range a.TrustedProxies {
		if p.Contains(ip.Unmap()) {
			return true
		}
	}
	return false
}

// ipKey: one IPv6 site usually holds a whole /64, so counting single addresses lets it guess from many of them.
func ipKey(ip netip.Addr) string {
	ip = ip.Unmap()
	if ip.Is6() {
		p, _ := ip.Prefix(64)
		return p.String()
	}
	return ip.String()
}

// kvFailed logs a store error on a throttle counter. Callers fail closed on it: an unreadable counter means
// the attempt is refused, so a store outage cannot switch brute-force protection off.
func kvFailed(err error) {
	if err != nil && !errors.Is(err, kv.ErrNotFound) {
		slog.Warn("login throttle store", "err", err)
	}
}

// FailLink / LinkThrottled count bad public-link tokens and passwords in their own bucket, so
// hammering /s/... from an IP cannot lock that IP out of normal logins.
func (a *Auth) FailLink(r *http.Request) {
	logs.AuthEvent(r.Context(), slog.LevelWarn, "public link refused", "")
	if _, err := a.KV.Incr(r.Context(), "lfail:"+a.ClientIP(r), failWindow); err != nil {
		kvFailed(err)
	}
}
func (a *Auth) LinkThrottled(r *http.Request) bool {
	n, err := a.counted(r.Context(), "lfail:"+a.ClientIP(r))
	kvFailed(err)
	return err != nil || n >= maxFailures
}

// maxFlowStarts is how many Login Flow v2 flows one IP may start per failWindow. Each flow stores a few hundred
// bytes for 20 minutes, and starting one needs no login.
const maxFlowStarts = 20

// FlowStartAllowed counts a Login Flow start from the client IP and reports whether it is within the limit.
func (a *Auth) FlowStartAllowed(r *http.Request) bool {
	n, err := a.KV.Incr(r.Context(), "lfs:"+a.ClientIP(r), failWindow)
	if err != nil {
		kvFailed(err)
		return false // store down: refuse the flow start rather than allow unlimited starts
	}
	return n <= maxFlowStarts
}

// maxOIDCStarts is how many single sign-on starts one address may make per failWindow. Each start stores up to about
// 2 KB for 10 minutes and needs no login. It is higher than maxFlowStarts because an office shares one address.
const maxOIDCStarts = 200

// OIDCStartAllowed counts a single sign-on start from the client IP and reports whether it is within the limit.
func (a *Auth) OIDCStartAllowed(r *http.Request) bool {
	n, err := a.KV.Incr(r.Context(), "ols:"+a.ClientIP(r), failWindow)
	kvFailed(err)
	return err == nil && n <= maxOIDCStarts // store down: refuse, as in FlowStartAllowed
}

// Failures are counted per (IP, username) so users behind one NAT or proxy do not lock each other out,
// plus a much higher per-IP ceiling against one address guessing many usernames.
const maxFailuresPerIP = 10 * maxFailures

// maxFailuresPerAccount counts failures for one username from every address. It stops distributed guessing from
// many addresses. Trade-off: anyone can lock an account out for failWindow by sending this many bad passwords.
// shortcut: the ceiling lets anyone lock a victim out; add 2FA/captcha to lift it.
const maxFailuresPerAccount = 10 * maxFailures

// keyLocks serialise password checks per client address and guesses per public link. Without them, parallel requests
// all read the counters before any of them records a failure, so one key could exceed the limits. Single node only
// (see HANDOVER). shortcut: the lock is held through the bcrypt check, so keys sharing a bucket wait on each other;
// 1024 buckets make that rare. Split the check from the record if login latency shows it.
var keyLocks [1024]sync.Mutex

// KeyLock returns the lock for key. Keys that share a bucket wait on each other.
func KeyLock(key string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(key))
	return &keyLocks[h.Sum32()%uint32(len(keyLocks))]
}

// counted reads a failure counter. A missing key is zero; any other error means the count is unknown.
func (a *Auth) counted(ctx context.Context, key string) (int, error) {
	v, err := a.KV.Get(ctx, key)
	if errors.Is(err, kv.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, _ := strconv.Atoi(v)
	return n, nil
}

// UserKey hashes the name: a raw name can exceed the key-value index limit, and then the counter write fails silently.
func UserKey(ip, name string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(name)))
	return "fail:" + ip + ":" + hex.EncodeToString(sum[:])
}

// AccountKey is the account-wide failure counter for name, whatever the address.
func AccountKey(name string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(name)))
	return "failu:" + hex.EncodeToString(sum[:])
}

// AttemptLock holds the per-address check lock for r until the returned func runs (see keyLocks).
func (a *Auth) AttemptLock(r *http.Request) func() {
	mu := KeyLock(a.ClientIP(r))
	mu.Lock()
	return mu.Unlock
}

// Throttled reports whether password checks for name from the client IP are blocked.
func (a *Auth) Throttled(r *http.Request, name string) bool {
	blocked, err := a.throttleState(r, name)
	kvFailed(err)
	return err != nil || blocked // unknown counters: refuse, as Basic sign-in does
}

// throttleState reports whether password checks for name from r's address are blocked. A non-nil error means the
// counters could not be read, so the caller cannot tell whether the client is blocked.
func (a *Auth) throttleState(r *http.Request, name string) (bool, error) {
	ip := a.ClientIP(r)
	user, err := a.counted(r.Context(), UserKey(ip, name))
	if err != nil {
		return false, err
	}
	all, err := a.counted(r.Context(), "fail:"+ip)
	if err != nil {
		return false, err
	}
	account, err := a.counted(r.Context(), AccountKey(name))
	if err != nil {
		return false, err
	}
	return user >= maxFailures || all >= maxFailuresPerIP || account >= maxFailuresPerAccount, nil
}

// Fail records a failed login attempt for name from the client IP.
func (a *Auth) Fail(r *http.Request, name string) {
	ip := a.ClientIP(r)
	for _, key := range []string{UserKey(ip, name), "fail:" + ip, AccountKey(name)} {
		if _, err := a.KV.Incr(r.Context(), key, failWindow); err != nil {
			kvFailed(err)
		}
	}
}

// Authenticate checks Basic credentials, then the session cookie.
func (a *Auth) Authenticate(r *http.Request) (id *Identity, err error) {
	ctx := r.Context()
	defer func() {
		if err == nil {
			logs.SetUser(ctx, id.User.Username)
		}
	}()
	if name, pass, ok := r.BasicAuth(); ok {
		// App passwords are 288-bit random tokens, so they cannot be guessed and need no throttle. Checking them
		// first means a client with a revoked password, or a fixed new one, is not blocked by old failures.
		start := time.Now()
		u, ok, err := a.Users.CheckAppPassword(ctx, name, pass)
		if err != nil {
			return nil, a.checkFailed(r, "sign-in", start, err)
		}
		if ok {
			return &Identity{User: u, AppPassword: pass}, nil
		}
		// Held from the throttle check to the failure record, so this address's attempts run one at a time.
		start = time.Now()
		mu := KeyLock(a.ClientIP(r))
		mu.Lock()
		defer mu.Unlock()
		// Fail closed here: with the counters unreadable, password guesses are not limited, so refuse the check.
		// App passwords above and session cookies below are not affected.
		blocked, err := a.throttleState(r, name)
		if err != nil {
			return nil, a.checkFailed(r, "sign-in", start, err)
		}
		if blocked {
			logs.AuthEvent(ctx, slog.LevelWarn, "sign-in blocked after too many failures", name)
			return nil, ErrThrottled
		}
		u, ok, err = a.Users.CheckPassword(ctx, name, pass)
		if err != nil {
			return nil, a.checkFailed(r, "sign-in", start, err)
		}
		if ok {
			a.KV.Delete(ctx, UserKey(a.ClientIP(r), name))
			return &Identity{User: u}, nil
		}
		a.Fail(r, name)
		logs.AuthEvent(ctx, slog.LevelWarn, "sign-in failed", name)
		return nil, ErrNoAuth
	}
	if id, ok := ctx.Value(gateKey{}).(*Identity); ok {
		return id, nil
	}
	if c, err := r.Cookie(cookieName); err == nil {
		// Only a missing session signs the browser out; any other error means it could not be checked.
		start := time.Now()
		// The row is the session: a deleted row (admin password reset, revoke) is over, and so is one past sessionTTL.
		var uid, created int64
		if err := a.Users.DB.QueryRow(ctx, `SELECT user_id, created_at FROM sessions WHERE token_hash = ?`, hash(c.Value)).Scan(&uid, &created); errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNoAuth
		} else if err != nil {
			return nil, a.checkFailed(r, "session", start, err)
		} else if time.Unix(created, 0).Add(sessionTTL).Before(time.Now()) {
			return nil, ErrNoAuth
		}
		u, err := a.Users.ByID(ctx, uid)
		if errors.Is(err, users.ErrNotFound) {
			return nil, ErrNoAuth
		} else if err != nil {
			return nil, a.checkFailed(r, "session", start, err)
		} else if u.Disabled {
			return nil, ErrNoAuth
		}
		return &Identity{User: u, Cookie: true}, nil
	}
	return nil, ErrNoAuth
}

// SameOrigin rejects cookie-authenticated state changes coming from other sites (CSRF).
func (a *Auth) SameOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, "PROPFIND":
		return true
	}
	o := r.Header.Get("Origin")
	if o == "" {
		o = r.Header.Get("Referer")
	}
	u, err := url.Parse(o)
	base, _ := url.Parse(a.BaseURL)
	return err == nil && u.Scheme == base.Scheme && u.Host == base.Host
}

// Require wraps h so it only runs for authenticated users. Basic-auth clients get a 401 challenge.
func (a *Auth) Require(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := a.Authenticate(r)
		if err == ErrThrottled {
			http.Error(w, "too many failed logins, try again later", http.StatusTooManyRequests)
			return
		}
		if err == ErrUnavailable {
			http.Error(w, "login temporarily unavailable, try again shortly", http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Basic realm="ncclone", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// A request that carries an Origin header comes from a browser page. Browsers also send cached Basic
		// credentials, so the same-origin rule must cover Basic auth too. Desktop clients send no Origin.
		if (id.Cookie || r.Header.Get("Origin") != "") && !a.SameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r.WithContext(With(r.Context(), id)))
	})
}

func hash(s string) string { return users.HashToken(s) }

// RandomToken returns 256 bits of randomness as hex.
func RandomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// StartSession logs the browser in as u. A session the browser already holds (another account's, on a shared
// computer) ends first, so it does not stay valid for its full lifetime.
func (a *Auth) StartSession(w http.ResponseWriter, r *http.Request, u *users.User) error {
	if err := a.dropSession(r); err != nil {
		slog.WarnContext(r.Context(), "sign-in: previous session not deleted", "err", err) // the new sign-in still goes ahead
	}
	tok := RandomToken()
	if err := a.recordSession(r, tok, u); err != nil {
		return err
	}
	// The password may have been reset or the account disabled after the caller checked it. The reset's revoke
	// runs after its password write, so either this check sees the change or the revoke deletes this row.
	if cur, err := a.Users.ByID(r.Context(), u.ID); err != nil || !cur.CredentialsEqual(u) {
		a.Users.DB.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = ?`, hash(tok))
		return ErrNoAuth
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: a.Secure, SameSite: http.SameSiteLaxMode})
	logs.SetUser(r.Context(), u.Username)
	logs.AuthEvent(r.Context(), slog.LevelInfo, "signed in", u.Username)
	return nil
}

// dropSession ends the browser session in r, if it has one. A failed delete leaves the row valid, so it is an error.
func (a *Auth) dropSession(r *http.Request) error {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil
	}
	_, err = a.Users.DB.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = ?`, hash(c.Value))
	return err
}

// EndSession signs out. The cookie stays if the session row could not be deleted, so the client can retry.
func (a *Auth) EndSession(w http.ResponseWriter, r *http.Request) {
	if err := a.dropSession(r); err != nil {
		slog.ErrorContext(r.Context(), "sign-out: session not deleted", "err", err)
		http.Error(w, "sign-out failed, try again", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: a.Secure})
	logs.AuthEvent(r.Context(), slog.LevelInfo, "signed out", "")
}
