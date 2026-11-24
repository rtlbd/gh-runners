package main

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	cookieName   = "ghr_session"
	pwIterations = 210_000 // PBKDF2-HMAC-SHA256
)

var (
	usernameRe = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)
	dummySalt  = []byte("ghr-timing-dummy")
)

func derive(pw string, salt []byte, iter int) []byte {
	k, _ := pbkdf2.Key(sha256.New, pw, salt, iter, 32)
	return k
}

func setPassword(db *sql.DB, user, pw string) error {
	if !usernameRe.MatchString(user) {
		return errors.New("username may contain letters, digits and . _ @ - (max 64)")
	}
	if len(pw) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	_, err := db.Exec(`INSERT INTO users(username,pass_hash,salt,iterations,created_at) VALUES(?,?,?,?,?)
		ON CONFLICT(username) DO UPDATE SET pass_hash=excluded.pass_hash, salt=excluded.salt, iterations=excluded.iterations`,
		user, derive(pw, salt, pwIterations), salt, pwIterations, time.Now().Unix())
	return err
}

// checkPassword runs the key derivation even for unknown users so that the response
// time does not reveal which usernames exist.
func checkPassword(db *sql.DB, user, pw string) (int64, bool) {
	var (
		id   int64
		h    []byte
		salt []byte
		iter int
	)
	if err := db.QueryRow(`SELECT id, pass_hash, salt, iterations FROM users WHERE username=?`, user).Scan(&id, &h, &salt, &iter); err != nil {
		derive(pw, dummySalt, pwIterations)
		return 0, false
	}
	return id, subtle.ConstantTimeCompare(derive(pw, salt, iter), h) == 1
}

func newToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func tokenHash(t string) string {
	s := sha256.Sum256([]byte(t))
	return hex.EncodeToString(s[:])
}

type User struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type ctxKey int

const userKey ctxKey = 1

func userOf(r *http.Request) *User {
	u, _ := r.Context().Value(userKey).(*User)
	if u == nil {
		return &User{Name: "?"}
	}
	return u
}

func (a *App) currentUser(r *http.Request) (*User, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return nil, false
	}
	var (
		u   User
		exp int64
	)
	err = a.db.QueryRow(`SELECT u.id, u.username, s.expires_at FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ?`, tokenHash(c.Value)).Scan(&u.ID, &u.Name, &exp)
	if err != nil || exp < time.Now().Unix() {
		return nil, false
	}
	return &u, true
}

func (a *App) startSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	tok := newToken()
	now := time.Now()
	_, err := a.db.Exec(`INSERT INTO sessions(token_hash,user_id,created_at,expires_at,ip,ua) VALUES(?,?,?,?,?,?)`,
		tokenHash(tok), userID, now.Unix(), now.Add(a.cfg.SessionTTL).Unix(), a.clientIP(r), trunc(r.UserAgent(), 200))
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: isHTTPS(r), MaxAge: int(a.cfg.SessionTTL.Seconds()),
	})
	return nil
}

func (a *App) endSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		_, _ = a.db.Exec(`DELETE FROM sessions WHERE token_hash=?`, tokenHash(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r), MaxAge: -1})
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (a *App) clientIP(r *http.Request) string {
	// Cloudflare Access has vouched for this request: its connecting-IP header is genuine.
	if ip, _ := r.Context().Value(accessIPKey).(string); ip != "" {
		return ip
	}
	if a.cfg.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			return strings.TrimSpace(strings.Split(xff, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// setupAllowed is what a user without two-factor sign-in may still do when REQUIRE_2FA is on.
var setupAllowed = map[string]bool{
	"/api/me": true, "/api/logout": true, "/api/password": true,
	"/api/2fa/setup": true, "/api/2fa/enable": true,
}

// requireAuth protects API handlers. State-changing requests must also carry the
// X-GHR header, which a cross-site form or image cannot add (CSRF protection on top
// of the SameSite=Strict cookie).
func (a *App) requireAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.currentUser(r)
		if !ok {
			jsonError(w, http.StatusUnauthorized, "login required")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-GHR") != "1" {
			jsonError(w, http.StatusForbidden, "missing X-GHR header")
			return
		}
		if a.cfg.Require2FA && !a.hasTOTP(u.ID) && !setupAllowed[r.URL.Path] {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "set up two-factor sign-in first (Settings)", "code": "2fa_required"})
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), userKey, u)))
	}
}

// Limiter slows down password guessing: after 5 failures for the same key the key is
// locked for 1, 2, 4, 8 and at most 16 minutes.
type Limiter struct {
	mu sync.Mutex
	m  map[string]*attempts
}

type attempts struct {
	fails int
	until time.Time
}

func newLimiter() *Limiter { return &Limiter{m: map[string]*attempts{}} }

func (l *Limiter) wait(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.m[key]; a != nil && time.Now().Before(a.until) {
		return time.Until(a.until).Round(time.Second)
	}
	return 0
}

func (l *Limiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.m[key]
	if a == nil {
		a = &attempts{}
		l.m[key] = a
	}
	a.fails++
	if a.fails >= 5 {
		a.until = time.Now().Add(time.Minute << min(a.fails-5, 4))
	}
}

func (l *Limiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.m, key)
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
