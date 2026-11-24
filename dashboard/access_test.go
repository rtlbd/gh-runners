package main

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// idp plays Cloudflare: it publishes signing keys and signs tokens.
type idp struct {
	mu      sync.Mutex
	key     *rsa.PrivateKey
	kid     string
	down    bool
	fetches atomic.Int32
	srv     *httptest.Server
}

func newIdP(t *testing.T) *idp {
	t.Helper()
	p := &idp{key: mustKey(t), kid: "key-1"}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.fetches.Add(1)
		p.mu.Lock()
		defer p.mu.Unlock()
		if r.URL.Path != "/cdn-cgi/access/certs" || p.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwkOf(p.kid, &p.key.PublicKey), map[string]any{"kid": "ec", "kty": "EC"}}})
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func mustKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func jwkOf(kid string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{"kid": kid, "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())}
}

func (p *idp) setKey(k *rsa.PrivateKey, kid string) {
	p.mu.Lock()
	p.key, p.kid = k, kid
	p.mu.Unlock()
}

func (p *idp) setDown(d bool) { p.mu.Lock(); p.down = d; p.mu.Unlock() }

func (p *idp) access(t *testing.T, now *time.Time, aud string) *Access {
	t.Helper()
	a := newAccess("acme", aud)
	a.certsURL = p.srv.URL + "/cdn-cgi/access/certs"
	a.now = func() time.Time { return *now }
	return a
}

func b64(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

func claims(now time.Time, mod func(map[string]any)) map[string]any {
	c := map[string]any{
		"iss": "https://acme.cloudflareaccess.com", "aud": []string{"aud-1"}, "email": "alice@example.com", "sub": "user-1",
		"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix(), "type": "app",
	}
	if mod != nil {
		mod(c)
	}
	return c
}

// sign makes a token the way Cloudflare does: RS256 over header.payload.
func sign(key *rsa.PrivateKey, header, payload map[string]any) string {
	signing := b64(header) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func rs256(kid string) map[string]any {
	return map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid}
}

func TestAccessTeamHost(t *testing.T) {
	for in, want := range map[string]string{
		"acme": "acme.cloudflareaccess.com", "ACME": "acme.cloudflareaccess.com", " acme ": "acme.cloudflareaccess.com",
		"acme.cloudflareaccess.com": "acme.cloudflareaccess.com", "https://acme.cloudflareaccess.com/": "acme.cloudflareaccess.com",
		"https://Acme.CloudflareAccess.com": "acme.cloudflareaccess.com", "": "",
	} {
		if got := accessTeamHost(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	a := newAccess("acme", " aud-1, aud-2 ,, ")
	if a.issuer != "https://acme.cloudflareaccess.com" || a.certsURL != "https://acme.cloudflareaccess.com/cdn-cgi/access/certs" ||
		len(a.auds) != 2 || a.auds[0] != "aud-1" || a.auds[1] != "aud-2" {
		t.Fatalf("access: %+v", a)
	}
	for _, c := range []struct {
		team, aud string
		bad       bool
	}{
		{"", "", false}, {"acme", "aud", false}, {"acme", "", true}, {"", "aud", true}, {"  ", "aud", true},
	} {
		if err := validateAccessConfig(c.team, c.aud); (err != nil) != c.bad {
			t.Errorf("validate(%q,%q): %v", c.team, c.aud, err)
		}
	}
}

func TestAccessAcceptsAValidToken(t *testing.T) {
	p := newIdP(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	a := p.access(t, &now, "aud-1")
	id, err := a.Verify(context.Background(), sign(p.key, rs256("key-1"), claims(now, nil)))
	if err != nil || id.Email != "alice@example.com" || id.Sub != "user-1" {
		t.Fatalf("%+v %v", id, err)
	}
	// "aud" as a plain string, as a list with other applications, and with several accepted applications.
	for _, aud := range []any{"aud-1", []string{"other", "aud-1"}} {
		if _, err := a.Verify(context.Background(), sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["aud"] = aud }))); err != nil {
			t.Errorf("aud %v: %v", aud, err)
		}
	}
	multi := p.access(t, &now, "aud-0, aud-1")
	if _, err := multi.Verify(context.Background(), sign(p.key, rs256("key-1"), claims(now, nil))); err != nil {
		t.Errorf("second of several audiences: %v", err)
	}
	// The key set is fetched once and reused.
	for i := 0; i < 5; i++ {
		_, _ = a.Verify(context.Background(), sign(p.key, rs256("key-1"), claims(now, nil)))
	}
	if n := p.fetches.Load(); n != 2 { // one for a, one for multi
		t.Fatalf("key fetches: %d", n)
	}
}

func TestAccessRejects(t *testing.T) {
	p := newIdP(t)
	other := mustKey(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	a := p.access(t, &now, "aud-1")
	ctx := context.Background()

	pubDER, _ := x509.MarshalPKIXPublicKey(&p.key.PublicKey)
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	hs256 := func() string { // the classic confusion attack: an HMAC "signed" with the public key
		signing := b64(map[string]any{"alg": "HS256", "typ": "JWT", "kid": "key-1"}) + "." + b64(claims(now, nil))
		m := hmac.New(sha256.New, pubPEM)
		m.Write([]byte(signing))
		return signing + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	}
	good := sign(p.key, rs256("key-1"), claims(now, nil))
	parts := strings.Split(good, ".")
	tampered := parts[0] + "." + b64(claims(now, func(c map[string]any) { c["email"] = "mallory@example.com" })) + "." + parts[2]

	cases := map[string]string{
		"expired":                sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["exp"] = now.Add(-time.Minute).Unix() })),
		"no exp":                 sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { delete(c, "exp") })),
		"not valid yet":          sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["nbf"] = now.Add(5 * time.Minute).Unix() })),
		"wrong issuer":           sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["iss"] = "https://evil.cloudflareaccess.com" })),
		"issuer with slash":      sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["iss"] = "https://acme.cloudflareaccess.com/" })),
		"no issuer":              sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { delete(c, "iss") })),
		"wrong audience":         sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["aud"] = []string{"aud-2"} })),
		"empty audience":         sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["aud"] = []string{} })),
		"no audience":            sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { delete(c, "aud") })),
		"audience of wrong type": sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["aud"] = 7 })),
		"signed by another key":  sign(other, rs256("key-1"), claims(now, nil)),
		"tampered claims":        tampered,
		"alg none":               b64(map[string]any{"alg": "none", "typ": "JWT", "kid": "key-1"}) + "." + b64(claims(now, nil)) + ".",
		"alg none with sig":      b64(map[string]any{"alg": "none", "kid": "key-1"}) + "." + b64(claims(now, nil)) + "." + parts[2],
		"alg HS256 with pubkey":  hs256(),
		"alg lowercase":          sign(p.key, map[string]any{"alg": "rs256", "kid": "key-1"}, claims(now, nil)),
		"alg RS512":              sign(p.key, map[string]any{"alg": "RS512", "kid": "key-1"}, claims(now, nil)),
		"no kid":                 sign(p.key, map[string]any{"alg": "RS256"}, claims(now, nil)),
		"unknown kid":            sign(p.key, rs256("nope"), claims(now, nil)),
		"kid of a non-RSA key":   sign(p.key, rs256("ec"), claims(now, nil)),
		"empty":                  "",
		"two parts":              parts[0] + "." + parts[1],
		"four parts":             good + ".x",
		"garbage":                "not.a.jwt",
		"bad header base64":      "!!!." + parts[1] + "." + parts[2],
		"bad signature base64":   parts[0] + "." + parts[1] + ".!!!",
		"truncated signature":    parts[0] + "." + parts[1] + "." + parts[2][:20],
		"huge":                   strings.Repeat("a", 20<<10),
	}
	for name, tok := range cases {
		if id, err := a.Verify(ctx, tok); err == nil {
			t.Errorf("%s: accepted as %+v", name, id)
		}
	}
	// The unmodified token is still fine afterwards.
	if _, err := a.Verify(ctx, good); err != nil {
		t.Fatalf("good token: %v", err)
	}
}

func TestAccessTimeLeeway(t *testing.T) {
	p := newIdP(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	a := p.access(t, &now, "aud-1")
	ctx := context.Background()
	// A clock a few seconds off is tolerated, a minute off is not.
	justExpired := sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["exp"] = now.Add(-10 * time.Second).Unix() }))
	if _, err := a.Verify(ctx, justExpired); err != nil {
		t.Errorf("10 seconds past exp: %v", err)
	}
	soonValid := sign(p.key, rs256("key-1"), claims(now, func(c map[string]any) { c["nbf"] = now.Add(10 * time.Second).Unix() }))
	if _, err := a.Verify(ctx, soonValid); err != nil {
		t.Errorf("nbf in 10 seconds: %v", err)
	}
	// A token expires as time passes.
	tok := sign(p.key, rs256("key-1"), claims(now, nil))
	if _, err := a.Verify(ctx, tok); err != nil {
		t.Fatal(err)
	}
	now = now.Add(61 * time.Minute)
	if _, err := a.Verify(ctx, tok); err == nil {
		t.Fatal("an hour-old token was accepted")
	}
}

func TestAccessKeyRotationIsBounded(t *testing.T) {
	p := newIdP(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	a := p.access(t, &now, "aud-1")
	ctx := context.Background()
	if _, err := a.Verify(ctx, sign(p.key, rs256("key-1"), claims(now, nil))); err != nil {
		t.Fatal(err)
	}
	// Cloudflare rotates: the new key has a new id. After the minimum retry interval it is picked up.
	k2 := mustKey(t)
	p.setKey(k2, "key-2")
	now = now.Add(2 * time.Minute)
	if _, err := a.Verify(ctx, sign(k2, rs256("key-2"), claims(now, nil))); err != nil {
		t.Fatalf("token with a rotated key: %v", err)
	}
	// Garbage with unknown ids must not make the server hammer Cloudflare.
	before := p.fetches.Load()
	for i := 0; i < 50; i++ {
		_, _ = a.Verify(ctx, sign(k2, rs256(fmt.Sprintf("junk-%d", i)), claims(now, nil)))
	}
	if n := p.fetches.Load() - before; n > 1 {
		t.Fatalf("%d fetches for 50 unknown key ids within a minute", n)
	}
	now = now.Add(2 * time.Minute)
	_, _ = a.Verify(ctx, sign(k2, rs256("junk-x"), claims(now, nil)))
	if n := p.fetches.Load() - before; n > 2 {
		t.Fatalf("%d fetches", n)
	}
}

func TestAccessWhenCloudflareIsUnreachable(t *testing.T) {
	p := newIdP(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()

	// Never fetched, and nothing to fetch: refuse (fail closed).
	cold := p.access(t, &now, "aud-1")
	p.setDown(true)
	if _, err := cold.Verify(ctx, sign(p.key, rs256("key-1"), claims(now, nil))); err == nil {
		t.Fatal("accepted without ever having seen the keys")
	}
	p.setDown(false)

	// Keys known, Cloudflare down: keep working for a while on the cached keys.
	a := p.access(t, &now, "aud-1")
	if _, err := a.Verify(ctx, sign(p.key, rs256("key-1"), claims(now, nil))); err != nil {
		t.Fatal(err)
	}
	p.setDown(true)
	now = now.Add(3 * time.Hour)
	if _, err := a.Verify(ctx, sign(p.key, rs256("key-1"), claims(now, nil))); err != nil {
		t.Fatalf("cached keys should carry a short outage: %v", err)
	}
	// ... but not forever.
	now = now.Add(25 * time.Hour)
	if _, err := a.Verify(ctx, sign(p.key, rs256("key-1"), claims(now, nil))); err == nil {
		t.Fatal("day-old keys that cannot be refreshed were still trusted")
	}
	// When Cloudflare is back, it works again.
	p.setDown(false)
	now = now.Add(2 * time.Minute)
	if _, err := a.Verify(ctx, sign(p.key, rs256("key-1"), claims(now, nil))); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
}

func TestAccessConcurrentVerify(t *testing.T) {
	p := newIdP(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	a := p.access(t, &now, "aud-1")
	tok := sign(p.key, rs256("key-1"), claims(now, nil))
	var wg sync.WaitGroup
	var bad atomic.Int32
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := a.Verify(context.Background(), tok); err != nil {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d concurrent verifications failed", bad.Load())
	}
}

// ---- the guard in front of the whole dashboard ---------------------------------------------------------

type guarded struct {
	*opsServer
	idp   *idp
	now   *time.Time
	srv   *httptest.Server
	token func(mod func(map[string]any)) string
}

func newGuarded(t *testing.T) *guarded {
	t.Helper()
	p := newIdP(t)
	now := time.Now() // the guard runs on the real clock of the handler
	o := newOpsServer(t, Config{AccessTeam: "acme", AccessAUD: "aud-1"})
	o.app.access = p.access(t, &now, "aud-1")
	o.app.access.now = time.Now
	srv := httptest.NewServer(o.app.routes())
	t.Cleanup(srv.Close)
	return &guarded{opsServer: o, idp: p, now: &now, srv: srv, token: func(mod func(map[string]any)) string {
		return sign(p.key, rs256("key-1"), claims(time.Now(), mod))
	}}
}

// get sends a request straight to the dashboard with optional headers.
func (g *guarded) get(t *testing.T, method, path, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, g.srv.URL+path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp, sb.String()
}

func TestAccessGuardRefusesEverythingWithoutAToken(t *testing.T) {
	g := newGuarded(t)
	valid := map[string]string{accessHeader: g.token(nil)}

	// The health check stays open: Docker calls it from inside the container.
	if r, _ := g.get(t, "GET", "/healthz", "", nil); r.StatusCode != 200 {
		t.Fatalf("/healthz: %d", r.StatusCode)
	}
	// Everything else is refused without a token: the page, its files, the API, login.
	for _, c := range []struct{ method, path string }{
		{"GET", "/"}, {"GET", "/app.js"}, {"GET", "/style.css"}, {"GET", "/api/me"}, {"GET", "/api/overview"},
		{"POST", "/api/login"}, {"POST", "/api/login/2fa"}, {"GET", "/api/logs/runner-1"}, {"GET", "/api/usage.csv"}, {"GET", "/nothing-here"},
	} {
		r, body := g.get(t, c.method, c.path, `{"username":"admin","password":"super-secret"}`, map[string]string{"X-GHR": "1"})
		if r.StatusCode != 403 {
			t.Errorf("%s %s without a token: %d", c.method, c.path, r.StatusCode)
		}
		if strings.Contains(body, "signature") || strings.Contains(body, "audience") || strings.Contains(body, "issuer") {
			t.Errorf("the refusal explains too much: %q", body)
		}
	}
	// Invalid tokens: the same.
	for name, tok := range map[string]string{
		"expired":  g.token(func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }),
		"audience": g.token(func(c map[string]any) { c["aud"] = []string{"other"} }),
		"forged":   sign(mustKey(t), rs256("key-1"), claims(time.Now(), nil)),
		"junk":     "abc",
	} {
		if r, _ := g.get(t, "GET", "/api/me", "", map[string]string{accessHeader: tok}); r.StatusCode != 403 {
			t.Errorf("%s token: %d", name, r.StatusCode)
		}
	}
	// The same token in a cookie is not accepted: only the header Cloudflare adds counts.
	if r, _ := g.get(t, "GET", "/api/me", "", map[string]string{"Cookie": "CF_Authorization=" + g.token(nil)}); r.StatusCode != 403 {
		t.Errorf("token in a cookie: %d", r.StatusCode)
	}

	// With a valid token the request reaches the dashboard, which still wants its own sign-in.
	if r, _ := g.get(t, "GET", "/", "", valid); r.StatusCode != 200 {
		t.Fatalf("page with a token: %d", r.StatusCode)
	}
	if r, _ := g.get(t, "GET", "/api/me", "", valid); r.StatusCode != 401 {
		t.Fatalf("api with a token but without a dashboard login: %d", r.StatusCode)
	}
	hdr := map[string]string{accessHeader: g.token(nil), "X-GHR": "1"}
	r, _ := g.get(t, "POST", "/api/login", `{"username":"admin","password":"super-secret"}`, hdr)
	if r.StatusCode != 200 || len(r.Cookies()) == 0 {
		t.Fatalf("login through Access: %d", r.StatusCode)
	}
}

func TestAccessGuardOffByDefault(t *testing.T) {
	o := newOpsServer(t, Config{})
	if o.app.access != nil {
		t.Fatal("Access is on without configuration")
	}
	if r := o.do("GET", "/", "", false); r.StatusCode != 200 {
		t.Fatalf("page without Access configured: %d", r.StatusCode)
	}
	var me struct {
		Access struct {
			Enabled bool
			Email   string
		}
	}
	o.login(t)
	decode(t, o.do("GET", "/api/me", "", false), &me)
	if me.Access.Enabled || me.Access.Email != "" {
		t.Fatalf("me: %+v", me)
	}
}

// Behind Access, the address Cloudflare reports is trusted (only Cloudflare can pass the check);
// without it, such a header is ignored, so nobody can pick the address that is locked out.
func TestAccessClientAddress(t *testing.T) {
	g := newGuarded(t)
	login := func(extra map[string]string, user string) *http.Response {
		hdr := map[string]string{accessHeader: g.token(nil), "X-GHR": "1"}
		for k, v := range extra {
			hdr[k] = v
		}
		r, _ := g.get(t, "POST", "/api/login", fmt.Sprintf(`{"username":%q,"password":"super-secret"}`, user), hdr)
		return r
	}
	if r := login(map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}, "admin"); r.StatusCode != 200 {
		t.Fatalf("login: %d", r.StatusCode)
	}
	var ip, who string
	_ = g.app.db.QueryRow(`SELECT ip FROM sessions ORDER BY created_at DESC LIMIT 1`).Scan(&ip)
	_ = g.app.db.QueryRow(`SELECT target FROM audit WHERE action='login' ORDER BY id DESC LIMIT 1`).Scan(&who)
	if ip != "203.0.113.9" || who != "203.0.113.9 · alice@example.com" {
		t.Fatalf("session ip %q, audit %q", ip, who)
	}
	// A header that is not an address falls back to the connection's address.
	login(map[string]string{"Cf-Connecting-Ip": "not an ip; DROP TABLE"}, "admin")
	_ = g.app.db.QueryRow(`SELECT ip FROM sessions ORDER BY created_at DESC, rowid DESC LIMIT 1`).Scan(&ip)
	if ip != "127.0.0.1" {
		t.Fatalf("junk header: %q", ip)
	}
	// Failed logins are counted per Cloudflare-reported address: one visitor's mistakes do not lock another.
	for i := 0; i < 5; i++ {
		hdr := map[string]string{accessHeader: g.token(nil), "X-GHR": "1", "Cf-Connecting-Ip": "198.51.100.1"}
		g.get(t, "POST", "/api/login", `{"username":"someone","password":"wrong-password"}`, hdr)
	}
	r := login(map[string]string{"Cf-Connecting-Ip": "198.51.100.1"}, "other")
	if r.StatusCode != 429 {
		t.Fatalf("that address should be locked out: %d", r.StatusCode)
	}
	if r := login(map[string]string{"Cf-Connecting-Ip": "198.51.100.2"}, "admin"); r.StatusCode != 200 {
		t.Fatalf("another address must not be locked out: %d", r.StatusCode)
	}
}

func TestClientAddressHeaderIsIgnoredWithoutAccess(t *testing.T) {
	o := newOpsServer(t, Config{})
	srv := httptest.NewServer(o.app.routes())
	defer srv.Close()
	for i := 0; i < 5; i++ {
		req, _ := http.NewRequest("POST", srv.URL+"/api/login", strings.NewReader(`{"username":"admin","password":"wrong-password"}`))
		req.Header.Set("X-GHR", "1")
		req.Header.Set("Cf-Connecting-Ip", fmt.Sprintf("203.0.113.%d", i)) // a different "address" each time
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	req, _ := http.NewRequest("POST", srv.URL+"/api/login", strings.NewReader(`{"username":"admin","password":"super-secret"}`))
	req.Header.Set("X-GHR", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("spoofed addresses must not dodge the lock-out (the user is locked after five failures): %d", resp.StatusCode)
	}
}

func TestAccessIdentityShownInSettings(t *testing.T) {
	g := newGuarded(t)
	hdr := map[string]string{accessHeader: g.token(nil), "X-GHR": "1"}
	r, _ := g.get(t, "POST", "/api/login", `{"username":"admin","password":"super-secret"}`, hdr)
	var cookie string
	for _, c := range r.Cookies() {
		cookie = c.Name + "=" + c.Value
	}
	_, body := g.get(t, "GET", "/api/me", "", map[string]string{accessHeader: g.token(nil), "Cookie": cookie})
	var me struct {
		Access struct {
			Enabled bool
			Email   string
		}
	}
	if err := json.Unmarshal([]byte(body), &me); err != nil || !me.Access.Enabled || me.Access.Email != "alice@example.com" {
		t.Fatalf("me: %s", body)
	}
}
