package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Cloudflare Access sits in front of the dashboard at Cloudflare's edge: nobody reaches it
// without signing in there (email code, Google, GitHub ...). Access then adds a signed
// token (a JWT) to every request it forwards. When CF_ACCESS_TEAM_DOMAIN and CF_ACCESS_AUD
// are set, the dashboard checks that token on every request, so a request that bypasses
// Cloudflare (straight to the server's address, through a forgotten port forward) is
// refused. The dashboard's own username, password and two-factor code still apply on top.

const accessHeader = "Cf-Access-Jwt-Assertion"

// AccessIdentity is who Cloudflare Access let in.
type AccessIdentity struct {
	Email string
	Sub   string
}

type Access struct {
	issuer   string   // https://TEAM.cloudflareaccess.com
	auds     []string // accepted "aud" values (the application's AUD tag)
	certsURL string
	hc       *http.Client
	now      func() time.Time

	mu       sync.Mutex
	keys     map[string]*rsa.PublicKey
	fetched  time.Time // last successful fetch
	tried    time.Time // last attempt, successful or not
	failLog  time.Time
	fetchCnt int
}

// accessTeamHost accepts "acme" or "acme.cloudflareaccess.com" (with or without https://).
func accessTeamHost(team string) string {
	t := strings.TrimSpace(team)
	t = strings.TrimPrefix(strings.TrimPrefix(t, "https://"), "http://")
	t = strings.TrimRight(t, "/")
	if t != "" && !strings.Contains(t, ".") {
		t += ".cloudflareaccess.com"
	}
	return strings.ToLower(t)
}

// validateAccessConfig refuses half a configuration: protection that is silently off is worse than none.
func validateAccessConfig(team, aud string) error {
	if (strings.TrimSpace(team) == "") != (strings.TrimSpace(aud) == "") {
		return errors.New("CF_ACCESS_TEAM_DOMAIN and CF_ACCESS_AUD must be set together")
	}
	return nil
}

func newAccess(team, aud string) *Access {
	host := accessTeamHost(team)
	a := &Access{
		issuer:   "https://" + host,
		certsURL: "https://" + host + "/cdn-cgi/access/certs",
		hc:       &http.Client{Timeout: 10 * time.Second},
		now:      time.Now,
		keys:     map[string]*rsa.PublicKey{},
	}
	for _, v := range strings.Split(aud, ",") {
		if v = strings.TrimSpace(v); v != "" {
			a.auds = append(a.auds, v)
		}
	}
	return a
}

type jwk struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	N   string `json:"n"`
	E   string `json:"e"`
}

const (
	keysMaxAge   = time.Hour      // refetch the signing keys this often
	keysMinRetry = time.Minute    // but never more often than this, whatever the token says
	keysStale    = 24 * time.Hour // keep using old keys this long when Cloudflare cannot be reached
)

// refresh loads Cloudflare's signing keys.
func (a *Access) refresh(ctx context.Context) error {
	a.tried = a.now()
	a.fetchCnt++
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.certsURL, nil)
	if err != nil {
		return err
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("signing keys: HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return fmt.Errorf("signing keys: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(n) == 0 || len(e) == 0 || len(e) > 4 {
			continue
		}
		exp := 0
		for _, b := range e {
			exp = exp<<8 | int(b)
		}
		if exp < 3 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}
	}
	if len(keys) == 0 {
		return errors.New("signing keys: none usable")
	}
	a.keys, a.fetched = keys, a.now()
	return nil
}

// key returns the public key for a token's key id, fetching the key set when it is missing
// (Cloudflare rotates keys) or old, but not more than once a minute.
func (a *Access) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	k, known := a.keys[kid]
	old := a.fetched.IsZero() || now.Sub(a.fetched) > keysMaxAge
	if (!known || old) && now.Sub(a.tried) >= keysMinRetry {
		if err := a.refresh(ctx); err != nil {
			if now.Sub(a.failLog) > time.Minute {
				a.failLog = now
				log.Printf("cloudflare access: %v", err)
			}
		}
		k, known = a.keys[kid]
	}
	if !known {
		return nil, errors.New("unknown signing key")
	}
	if now.Sub(a.fetched) > keysStale {
		return nil, errors.New("signing keys are too old and cannot be refreshed")
	}
	return k, nil
}

const accessLeeway = 30 * time.Second

func b64json(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Verify checks a Cloudflare Access token: RS256 signature by one of Cloudflare's keys, the
// right issuer, our application's audience, and the validity period.
func (a *Access) Verify(ctx context.Context, token string) (*AccessIdentity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 16<<10 {
		return nil, errors.New("not a JWT")
	}
	var h struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := b64json(parts[0], &h); err != nil {
		return nil, errors.New("bad header")
	}
	// Only RS256 is accepted: never "none", never an HMAC "signed" with the public key.
	if h.Alg != "RS256" || h.Kid == "" {
		return nil, errors.New("unsupported algorithm")
	}
	pub, err := a.key(ctx, h.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("bad signature encoding")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return nil, errors.New("bad signature")
	}
	var c struct {
		Iss   string          `json:"iss"`
		Aud   json.RawMessage `json:"aud"`
		Exp   *float64        `json:"exp"`
		Nbf   *float64        `json:"nbf"`
		Email string          `json:"email"`
		Sub   string          `json:"sub"`
	}
	if err := b64json(parts[1], &c); err != nil {
		return nil, errors.New("bad claims")
	}
	now := a.now()
	if c.Iss != a.issuer {
		return nil, errors.New("wrong issuer")
	}
	if c.Exp == nil || now.After(time.Unix(int64(*c.Exp), 0).Add(accessLeeway)) {
		return nil, errors.New("token expired")
	}
	if c.Nbf != nil && now.Add(accessLeeway).Before(time.Unix(int64(*c.Nbf), 0)) {
		return nil, errors.New("token not valid yet")
	}
	var audList []string
	var one string
	if json.Unmarshal(c.Aud, &audList) != nil {
		if json.Unmarshal(c.Aud, &one) != nil {
			return nil, errors.New("bad audience")
		}
		audList = []string{one}
	}
	okAud := false
	for _, got := range audList {
		for _, want := range a.auds {
			if got == want {
				okAud = true
			}
		}
	}
	if !okAud {
		return nil, errors.New("wrong audience")
	}
	return &AccessIdentity{Email: c.Email, Sub: c.Sub}, nil
}

type accessCtxKey int

const (
	accessIdentityKey accessCtxKey = 1
	accessIPKey       accessCtxKey = 2
)

func accessOf(r *http.Request) *AccessIdentity {
	id, _ := r.Context().Value(accessIdentityKey).(*AccessIdentity)
	return id
}

// accessGuard refuses every request without a valid Access token. /healthz stays open: the
// container's own health check calls it from inside, without Cloudflare.
func (a *App) accessGuard(next http.Handler) http.Handler {
	if a.access == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		tok := r.Header.Get(accessHeader)
		var id *AccessIdentity
		var err error
		if tok == "" {
			err = errors.New("no Cloudflare Access token")
		} else {
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			id, err = a.access.Verify(ctx, tok)
			cancel()
		}
		if err != nil {
			a.logAccessDenied(r, err)
			http.Error(w, "Access denied: open this site through Cloudflare Access.", http.StatusForbidden)
			return
		}
		ctx := context.WithValue(r.Context(), accessIdentityKey, id)
		// Only a request that passed Cloudflare can claim a client address through its headers.
		if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("Cf-Connecting-Ip"))); ip != nil {
			ctx = context.WithValue(ctx, accessIPKey, ip.String())
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *App) logAccessDenied(r *http.Request, err error) {
	a.access.mu.Lock()
	defer a.access.mu.Unlock()
	if now := a.access.now(); now.Sub(a.access.failLog) > time.Minute {
		a.access.failLog = now
		log.Printf("cloudflare access: refused %s from %s: %v", r.URL.Path, r.RemoteAddr, err)
	}
}
