package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- the algorithm, against published and independent values --------------------------------------

// RFC 4226, appendix D: the secret "12345678901234567890", counters 0 to 9.
func TestHOTPRFC4226(t *testing.T) {
	secret := []byte("12345678901234567890")
	want := []string{"755224", "287082", "359152", "969429", "338314", "254676", "287922", "162583", "399871", "520489"}
	for i, w := range want {
		if got := hotp(secret, uint64(i)); got != w {
			t.Errorf("counter %d: got %s want %s", i, got, w)
		}
	}
}

// RFC 6238, appendix B (SHA-1). The RFC lists 8 digits; the 6-digit code is their last 6.
func TestTOTPRFC6238(t *testing.T) {
	secret := []byte("12345678901234567890")
	for _, c := range []struct {
		unix int64
		code string
	}{
		{59, "287082"}, {1111111109, "081804"}, {1111111111, "050471"},
		{1234567890, "005924"}, {2000000000, "279037"}, {20000000000, "353130"},
	} {
		if got := totpCode(secret, time.Unix(c.unix, 0)); got != c.code {
			t.Errorf("t=%d: got %s want %s", c.unix, got, c.code)
		}
	}
}

// Values made by pyotp, an independent implementation, for random secrets and times.
func TestTOTPAgainstPyOTP(t *testing.T) {
	for _, c := range []struct {
		secret string
		unix   int64
		code   string
	}{
		{"BRXZASNSXLEH7IJKHNQTD4LIDVIYWE32GOEIIOOR", 1773856391, "445318"},
		{"C7XYZJ6CHWCMA7D5257LSA5SG353K5ZD", 1680986534, "569218"},
		{"IPPJEO53R55STNE3PYUZJJO6D7KRYWJ5RUKBWCVL", 1811969249, "979690"},
		{"JFNC7XKEU7BEBQIGMBVEIH4PSWVO26ST", 1625923578, "142715"},
		{"55XE3OFDCKASC7FNLD2BUJ3OYCHBSCKPVFNOBILN", 1638888934, "501759"},
		{"O7HCN5Z5HZ2DRBV3NIVSWTWFOLYUJWOG", 1887699461, "449424"},
		{"YQPZOB3WSLABOZPPPYCES4F6SH6I2WYCRQW6G56V", 1650535682, "838537"},
		{"USUJLVL6DZEYC2F4GG3RBY5N3S7BZJAO", 1796327743, "376628"},
	} {
		raw, err := decodeSecret(c.secret)
		if err != nil {
			t.Fatal(err)
		}
		if got := totpCode(raw, time.Unix(c.unix, 0)); got != c.code {
			t.Errorf("%s at %d: got %s want %s", c.secret, c.unix, got, c.code)
		}
		if _, ok := verifyTOTP(raw, c.code, time.Unix(c.unix, 0)); !ok {
			t.Errorf("%s at %d: verify refused the right code", c.secret, c.unix)
		}
	}
}

func TestVerifyWindowAndFormat(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	step := totpStep(now)
	code := func(d int64) string { return hotp(secret, uint64(step+d)) }

	if s, ok := verifyTOTP(secret, code(0), now); !ok || s != step {
		t.Fatalf("current step: %d %v", s, ok)
	}
	if s, ok := verifyTOTP(secret, code(-1), now); !ok || s != step-1 {
		t.Fatalf("previous step (clock drift): %d %v", s, ok)
	}
	if s, ok := verifyTOTP(secret, code(1), now); !ok || s != step+1 {
		t.Fatalf("next step (clock drift): %d %v", s, ok)
	}
	for _, d := range []int64{-2, 2, -10, 10} {
		if _, ok := verifyTOTP(secret, code(d), now); ok {
			t.Errorf("step %+d accepted", d)
		}
	}
	// People type spaces and dashes.
	c := code(0)
	if _, ok := verifyTOTP(secret, c[:3]+" "+c[3:], now); !ok {
		t.Error("a code with a space was refused")
	}
	if _, ok := verifyTOTP(secret, c[:3]+"-"+c[3:], now); !ok {
		t.Error("a code with a dash was refused")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef", "12345a", "０１２３４５", c + " "} {
		if bad == c+" " { // trailing space is stripped: that one is fine
			continue
		}
		if _, ok := verifyTOTP(secret, bad, now); ok {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, ok := verifyTOTP(secret, "000000", time.Unix(5, 0)); ok && hotp(secret, 0) != "000000" && hotp(secret, 1) != "000000" {
		t.Error("near the start of time: a wrong code was accepted")
	}
}

func TestSecretFormats(t *testing.T) {
	raw, text, err := newSecret()
	if err != nil || len(raw) != 20 || len(text) != 32 {
		t.Fatalf("new secret: %d bytes, %q, %v", len(raw), text, err)
	}
	raw2, _, _ := newSecret()
	if bytes.Equal(raw, raw2) {
		t.Fatal("two secrets are equal")
	}
	for _, variant := range []string{text, strings.ToLower(text), groupSecret(text), strings.ToLower(groupSecret(text)), text + "====", strings.ReplaceAll(groupSecret(text), " ", "-")} {
		got, err := decodeSecret(variant)
		if err != nil || !bytes.Equal(got, raw) {
			t.Errorf("%q does not decode to the secret: %v", variant, err)
		}
	}
	if _, err := decodeSecret("not base32 !!!"); err == nil {
		t.Error("garbage decoded")
	}
	if g := groupSecret("ABCDEFGHIJ"); g != "ABCD EFGH IJ" {
		t.Errorf("groupSecret: %q", g)
	}
}

func TestProvisioningURI(t *testing.T) {
	uri := totpURI("Runner Dashboard", "alice@example.com", "JBSWY3DPEHPK3PXP")
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "otpauth" || u.Host != "totp" {
		t.Fatalf("uri: %q %v", uri, err)
	}
	if got := strings.TrimPrefix(u.Path, "/"); got != "Runner Dashboard:alice@example.com" {
		t.Fatalf("label: %q", got)
	}
	q := u.Query()
	if q.Get("secret") != "JBSWY3DPEHPK3PXP" || q.Get("issuer") != "Runner Dashboard" || q.Get("algorithm") != "SHA1" || q.Get("digits") != "6" || q.Get("period") != "30" {
		t.Fatalf("query: %v", q)
	}
	if strings.Contains(uri, "+") {
		t.Fatalf("a space must be %%20, apps do not all read '+': %s", uri)
	}
	// Characters that need escaping do not break the link.
	weird := totpURI("A&B #1", "x y/z", "JBSWY3DPEHPK3PXP")
	wu, err := url.Parse(weird)
	if err != nil || wu.Query().Get("issuer") != "A&B #1" || wu.Query().Get("secret") != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("escaping: %q %v", weird, err)
	}
}

func TestQRRows(t *testing.T) {
	rows, err := qrRows(totpURI("Runner Dashboard", "alice", "JBSWY3DPEHPK3PXP"))
	if err != nil || len(rows) < 21 {
		t.Fatalf("qr: %d rows, %v", len(rows), err)
	}
	for i, r := range rows {
		if len(r) != len(rows) || strings.Trim(r, "01") != "" {
			t.Fatalf("row %d is not a square of 0 and 1: %q", i, r)
		}
	}
	// The three finder patterns: a 7x7 square with a ring and a 3x3 centre in three corners.
	n := len(rows)
	finder := []string{"1111111", "1000001", "1011101", "1011101", "1011101", "1000001", "1111111"}
	for _, corner := range [][2]int{{0, 0}, {0, n - 7}, {n - 7, 0}} {
		for dy, want := range finder {
			if got := rows[corner[0]+dy][corner[1] : corner[1]+7]; got != want {
				t.Fatalf("finder pattern at %v row %d: %s want %s", corner, dy, got, want)
			}
		}
	}
}

func TestRecoveryCodes(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		c, err := newRecoveryCode()
		if err != nil || len(c) != 11 || c[5] != '-' {
			t.Fatalf("code %q: %v", c, err)
		}
		if strings.ContainsAny(c, "01lLoO") {
			t.Fatalf("ambiguous character in %q", c)
		}
		if seen[c] {
			t.Fatalf("duplicate %q", c)
		}
		seen[c] = true
	}
	if recoveryHash("ABCDE-FGHIJ") != recoveryHash("abcde fghij") || recoveryHash("abcde-fghij") != recoveryHash("abcdefghij") {
		t.Fatal("recovery codes must be read without case, spaces and dashes")
	}
	if recoveryHash("abcde-fghij") == recoveryHash("abcde-fghik") {
		t.Fatal("different codes hash equal")
	}
}

// ---- the whole sign-in, over HTTP ---------------------------------------------------------------------

type twofaEnv struct {
	*opsServer
	clock *time.Time
}

// newTwoFAServer is a dashboard whose clock the test controls (a code is valid for 30 seconds).
func newTwoFAServer(t *testing.T, cfg Config) *twofaEnv {
	t.Helper()
	o := newOpsServer(t, cfg)
	clock := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	o.app.now = func() time.Time { return clock }
	return &twofaEnv{o, &clock}
}

func (e *twofaEnv) advance(d time.Duration) { *e.clock = e.clock.Add(d) }

// codeAt is what the user's phone shows now.
func (e *twofaEnv) code(t *testing.T, secretText string) string {
	t.Helper()
	raw, err := decodeSecret(secretText)
	if err != nil {
		t.Fatal(err)
	}
	return totpCode(raw, *e.clock)
}

type setupReply struct {
	Secret string
	URI    string
	QR     []string
	Error  string
}

// enroll turns two-factor on for admin and returns the secret and the recovery codes.
func (e *twofaEnv) enroll(t *testing.T) (secret string, recovery []string) {
	t.Helper()
	var s setupReply
	decode(t, e.do("POST", "/api/2fa/setup", `{"password":"super-secret"}`, true), &s)
	if s.Secret == "" || !strings.HasPrefix(s.URI, "otpauth://totp/") || len(s.QR) < 21 {
		t.Fatalf("setup: %+v", s)
	}
	secret = s.Secret
	var en struct {
		OK       bool
		Recovery []string
		Error    string
	}
	r := e.do("POST", "/api/2fa/enable", jsonBody(map[string]string{"code": e.code(t, secret)}), true)
	decode(t, r, &en)
	if r.StatusCode != 200 || !en.OK || len(en.Recovery) != recoveryCount {
		t.Fatalf("enable: %d %+v", r.StatusCode, en)
	}
	return secret, en.Recovery
}

func jsonBody(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

type loginReply struct {
	Name      string
	Needs2FA  bool
	Challenge string
	Error     string
}

func (e *twofaEnv) loginStep1(t *testing.T) (*http.Response, loginReply) {
	t.Helper()
	r := e.do("POST", "/api/login", `{"username":"admin","password":"super-secret"}`, true)
	var l loginReply
	decode(t, r, &l)
	return r, l
}

func (e *twofaEnv) step2(t *testing.T, challenge, code string) (*http.Response, loginReply) {
	t.Helper()
	r := e.do("POST", "/api/login/2fa", jsonBody(map[string]string{"challenge": challenge, "code": code}), true)
	var l loginReply
	decode(t, r, &l)
	return r, l
}

func (e *twofaEnv) signedIn() bool {
	r := e.do("GET", "/api/me", "", false)
	r.Body.Close()
	return r.StatusCode == 200
}

func TestTwoFactorFullFlow(t *testing.T) {
	e := newTwoFAServer(t, Config{})
	e.login(t)

	// Before it is on: nothing is asked for.
	var me struct {
		TwoFA struct {
			Enabled      bool
			RecoveryLeft int
			Required     bool
		}
	}
	decode(t, e.do("GET", "/api/me", "", false), &me)
	if me.TwoFA.Enabled || me.TwoFA.Required {
		t.Fatalf("me before: %+v", me)
	}

	// Setup needs the password.
	r := e.do("POST", "/api/2fa/setup", `{"password":"wrong-password"}`, true)
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("setup with a wrong password: %d", r.StatusCode)
	}
	if r := e.do("POST", "/api/2fa/setup", `{"password":"super-secret"}`, false); r.StatusCode != 403 {
		t.Fatalf("setup without the CSRF header: %d", r.StatusCode)
	}
	// A pending setup is not active: signing in still works with the password alone.
	var s setupReply
	decode(t, e.do("POST", "/api/2fa/setup", `{"password":"super-secret"}`, true), &s)
	if _, l := e.loginStep1(t); l.Needs2FA {
		t.Fatal("two-factor is on before it was confirmed")
	}
	// A wrong code does not turn it on.
	r = e.do("POST", "/api/2fa/enable", `{"code":"000000"}`, true)
	r.Body.Close()
	if r.StatusCode != 400 {
		t.Fatalf("enable with a wrong code: %d", r.StatusCode)
	}
	if e.app.hasTOTP(1) {
		t.Fatal("turned on by a wrong code")
	}
	// The QR code carries exactly the secret that is shown as text.
	uri, _ := url.Parse(s.URI)
	if got := uri.Query().Get("secret"); got != strings.ReplaceAll(s.Secret, " ", "") {
		t.Fatalf("QR/link secret %q differs from the text %q", got, s.Secret)
	}

	// Confirm with the code from the app.
	var en struct {
		Recovery []string
	}
	r = e.do("POST", "/api/2fa/enable", jsonBody(map[string]string{"code": e.code(t, s.Secret)}), true)
	decode(t, r, &en)
	if r.StatusCode != 200 || len(en.Recovery) != recoveryCount {
		t.Fatalf("enable: %d %+v", r.StatusCode, en)
	}
	decode(t, e.do("GET", "/api/me", "", false), &me)
	if !me.TwoFA.Enabled || me.TwoFA.RecoveryLeft != recoveryCount {
		t.Fatalf("me after: %+v", me)
	}
	if r := e.do("POST", "/api/2fa/setup", `{"password":"super-secret"}`, true); r.StatusCode != 409 {
		t.Fatalf("a second setup while it is on: %d", r.StatusCode)
	}

	// Sign out; now a password is not enough.
	e.do("POST", "/api/logout", "", true).Body.Close()
	r, l := e.loginStep1(t)
	if r.StatusCode != 200 || !l.Needs2FA || l.Challenge == "" || e.signedIn() {
		t.Fatalf("step 1: %d %+v signedIn=%v", r.StatusCode, l, e.signedIn())
	}
	// The code that confirmed the setup is spent: it cannot sign in within the same 30 seconds.
	if r, _ := e.step2(t, l.Challenge, e.code(t, s.Secret)); r.StatusCode != 401 {
		t.Fatalf("the code used at setup worked again: %d", r.StatusCode)
	}
	// A wrong code, then the right one in the next step.
	e.advance(30 * time.Second)
	_, l = e.loginStep1(t)
	if r, _ := e.step2(t, l.Challenge, "123456"); r.StatusCode != 401 || e.signedIn() {
		t.Fatalf("wrong code: %d", r.StatusCode)
	}
	r, done := e.step2(t, l.Challenge, e.code(t, s.Secret))
	if r.StatusCode != 200 || done.Name != "admin" || !e.signedIn() {
		t.Fatalf("right code: %d %+v signedIn=%v", r.StatusCode, done, e.signedIn())
	}
	// The challenge is used up.
	if r, _ := e.step2(t, l.Challenge, e.code(t, s.Secret)); r.StatusCode != 401 {
		t.Fatalf("a finished challenge worked again: %d", r.StatusCode)
	}
	// And a used code is refused in a new sign-in within its 30 seconds.
	e.do("POST", "/api/logout", "", true).Body.Close()
	_, l = e.loginStep1(t)
	if r, _ := e.step2(t, l.Challenge, e.code(t, s.Secret)); r.StatusCode != 401 {
		t.Fatalf("replay of a used code: %d", r.StatusCode)
	}
	// The next step's code is fine, also the previous step's if it was not used (clock drift).
	e.advance(30 * time.Second)
	_, l = e.loginStep1(t)
	if r, _ := e.step2(t, l.Challenge, e.code(t, s.Secret)); r.StatusCode != 200 {
		t.Fatalf("next code: %d", r.StatusCode)
	}

	// A recovery code signs in once.
	e.do("POST", "/api/logout", "", true).Body.Close()
	_, l = e.loginStep1(t)
	rc := en.Recovery[0]
	if r, _ := e.step2(t, l.Challenge, strings.ToUpper(rc)); r.StatusCode != 200 {
		t.Fatalf("recovery code: %d", r.StatusCode)
	}
	e.do("POST", "/api/logout", "", true).Body.Close()
	_, l = e.loginStep1(t)
	if r, _ := e.step2(t, l.Challenge, rc); r.StatusCode != 401 {
		t.Fatalf("a recovery code worked twice: %d", r.StatusCode)
	}
	if r, _ := e.step2(t, l.Challenge, strings.ReplaceAll(en.Recovery[1], "-", "")); r.StatusCode != 200 {
		t.Fatalf("recovery code typed without the dash: %d", r.StatusCode)
	}
	decode(t, e.do("GET", "/api/me", "", false), &me)
	if me.TwoFA.RecoveryLeft != recoveryCount-2 {
		t.Fatalf("recovery codes left: %d", me.TwoFA.RecoveryLeft)
	}

	// Every step is in the activity log.
	rows, _ := e.app.db.Query(`SELECT action, result FROM audit ORDER BY id`)
	var acts []string
	for rows.Next() {
		var a, res string
		_ = rows.Scan(&a, &res)
		acts = append(acts, a+"|"+res)
	}
	rows.Close()
	joined := strings.Join(acts, ";")
	for _, want := range []string{"2fa-enable|ok", "login-2fa-failed|", "login|ok, two-factor"} {
		if !strings.Contains(joined, want) {
			t.Errorf("audit lacks %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, s.Secret) || strings.Contains(joined, rc) {
		t.Fatal("a secret reached the activity log")
	}
}

func TestTwoFactorChallengeLimits(t *testing.T) {
	e := newTwoFAServer(t, Config{})
	e.login(t)
	secret, _ := e.enroll(t)
	e.do("POST", "/api/logout", "", true).Body.Close()
	e.advance(time.Minute)

	// A challenge expires.
	_, l := e.loginStep1(t)
	e.advance(challengeTTL + time.Second)
	if r, _ := e.step2(t, l.Challenge, e.code(t, secret)); r.StatusCode != 401 {
		t.Fatalf("expired challenge: %d", r.StatusCode)
	}
	// An invented challenge is refused.
	if r, _ := e.step2(t, "made-up", "123456"); r.StatusCode != 401 {
		t.Fatalf("unknown challenge: %d", r.StatusCode)
	}
	// Step 2 does not work without step 1, and a missing field is an error, not a crash.
	if r := e.do("POST", "/api/login/2fa", `{}`, true); r.StatusCode != 401 {
		t.Fatalf("empty: %d", r.StatusCode)
	}
	if r := e.do("POST", "/api/login/2fa", `not json`, true); r.StatusCode != 400 {
		t.Fatalf("bad json: %d", r.StatusCode)
	}
	// Five wrong codes end that sign-in, even the right code afterwards.
	e.advance(time.Minute)
	_, l = e.loginStep1(t)
	for i := 0; i < challengeMax-1; i++ {
		if r, _ := e.step2(t, l.Challenge, "000000"); r.StatusCode != 401 {
			t.Fatalf("wrong code %d: %d", i, r.StatusCode)
		}
	}
	// The fifth failure locks the account too (5 failures per user), so wait out the lock.
	e.app.limiter.reset("user:admin")
	e.app.limiter.reset("ip:127.0.0.1")
	if r, _ := e.step2(t, l.Challenge, "000000"); r.StatusCode != 401 {
		t.Fatalf("fifth wrong code: %d", r.StatusCode)
	}
	e.app.limiter.reset("user:admin")
	e.app.limiter.reset("ip:127.0.0.1")
	if r, _ := e.step2(t, l.Challenge, e.code(t, secret)); r.StatusCode != 401 {
		t.Fatalf("a challenge that had five wrong codes accepted the right one: %d", r.StatusCode)
	}
}

// A right password must not wipe the failed-code counter: otherwise an attacker who knows the
// password could guess codes forever, five at a time.
func TestTwoFactorGuessingIsSlowedDown(t *testing.T) {
	e := newTwoFAServer(t, Config{})
	e.login(t)
	secret, _ := e.enroll(t)
	e.do("POST", "/api/logout", "", true).Body.Close()
	e.advance(time.Minute)

	wrong := 0
	for round := 0; round < 4 && wrong < 5; round++ {
		r, l := e.loginStep1(t)
		if r.StatusCode == 429 {
			break
		}
		for i := 0; i < 2 && wrong < 5; i++ {
			if r, _ := e.step2(t, l.Challenge, "000000"); r.StatusCode == 401 {
				wrong++
			}
		}
	}
	if wrong != 5 {
		t.Fatalf("expected five wrong guesses across new sign-ins, got %d", wrong)
	}
	// Locked now: the password step and the code step both refuse, also with the right code.
	if r, _ := e.loginStep1(t); r.StatusCode != 429 {
		t.Fatalf("password step while locked: %d", r.StatusCode)
	}
	e.app.limiter.reset("user:admin")
	e.app.limiter.reset("ip:127.0.0.1")
	_, l := e.loginStep1(t)
	// Lock again with five wrong codes, then try the right code.
	for i := 0; i < 5; i++ {
		e.app.limiter.fail("user:admin")
	}
	if r, _ := e.step2(t, l.Challenge, e.code(t, secret)); r.StatusCode != 429 {
		t.Fatalf("code step while locked: %d", r.StatusCode)
	}
	// A successful sign-in clears the counters.
	e.app.limiter.reset("user:admin")
	e.app.limiter.reset("ip:127.0.0.1")
	e.app.limiter.fail("user:admin")
	e.app.limiter.fail("user:admin")
	if r, _ := e.step2(t, l.Challenge, e.code(t, secret)); r.StatusCode != 200 {
		t.Fatalf("right code: %d", r.StatusCode)
	}
	if d := e.app.limiter.wait("user:admin"); d != 0 {
		t.Fatalf("counter not reset: %v", d)
	}
}

func TestTwoFactorDisableAndRecoveryCodes(t *testing.T) {
	e := newTwoFAServer(t, Config{})
	e.login(t)
	secret, recovery := e.enroll(t)
	e.advance(30 * time.Second)

	// Regenerating needs password and code; the old codes stop working.
	r := e.do("POST", "/api/2fa/recovery", jsonBody(map[string]string{"password": "wrong-pass", "code": e.code(t, secret)}), true)
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("recovery with a wrong password: %d", r.StatusCode)
	}
	r = e.do("POST", "/api/2fa/recovery", jsonBody(map[string]string{"password": "super-secret", "code": "000000"}), true)
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("recovery with a wrong code: %d", r.StatusCode)
	}
	var fresh struct{ Recovery []string }
	r = e.do("POST", "/api/2fa/recovery", jsonBody(map[string]string{"password": "super-secret", "code": e.code(t, secret)}), true)
	decode(t, r, &fresh)
	if r.StatusCode != 200 || len(fresh.Recovery) != recoveryCount || fresh.Recovery[0] == recovery[0] {
		t.Fatalf("new recovery codes: %d %+v", r.StatusCode, fresh)
	}
	e.do("POST", "/api/logout", "", true).Body.Close()
	_, l := e.loginStep1(t)
	if r, _ := e.step2(t, l.Challenge, recovery[0]); r.StatusCode != 401 {
		t.Fatalf("an old recovery code still works: %d", r.StatusCode)
	}
	e.app.limiter.reset("user:admin")
	e.app.limiter.reset("ip:127.0.0.1")
	if r, _ := e.step2(t, l.Challenge, fresh.Recovery[0]); r.StatusCode != 200 {
		t.Fatalf("a new recovery code: %d", r.StatusCode)
	}

	// Turning it off needs the password and a code, and changes nothing otherwise.
	e.advance(30 * time.Second)
	r = e.do("POST", "/api/2fa/disable", jsonBody(map[string]string{"password": "super-secret", "code": "000000"}), true)
	r.Body.Close()
	if r.StatusCode != 403 || !e.app.hasTOTP(1) {
		t.Fatalf("disable with a wrong code: %d", r.StatusCode)
	}
	r = e.do("POST", "/api/2fa/disable", jsonBody(map[string]string{"password": "nope-nope", "code": e.code(t, secret)}), true)
	r.Body.Close()
	if r.StatusCode != 403 || !e.app.hasTOTP(1) {
		t.Fatalf("disable with a wrong password: %d", r.StatusCode)
	}
	r = e.do("POST", "/api/2fa/disable", jsonBody(map[string]string{"password": "super-secret", "code": e.code(t, secret)}), true)
	r.Body.Close()
	if r.StatusCode != 200 || e.app.hasTOTP(1) || e.app.recoveryLeft(1) != 0 {
		t.Fatalf("disable: %d totp=%v codes=%d", r.StatusCode, e.app.hasTOTP(1), e.app.recoveryLeft(1))
	}
	if r := e.do("POST", "/api/2fa/disable", `{}`, true); r.StatusCode != 409 {
		t.Fatalf("disable when off: %d", r.StatusCode)
	}
	e.do("POST", "/api/logout", "", true).Body.Close()
	if _, l := e.loginStep1(t); l.Needs2FA || !e.signedIn() {
		t.Fatal("password-only sign-in should work again")
	}
}

func TestTwoFactorRequired(t *testing.T) {
	e := newTwoFAServer(t, Config{Require2FA: true})
	e.login(t)
	// Allowed: what is needed to set it up.
	for _, p := range []string{"/api/me"} {
		if r := e.do("GET", p, "", false); r.StatusCode != 200 {
			t.Fatalf("GET %s: %d", p, r.StatusCode)
		}
	}
	// Everything else is blocked with a code the page can recognise.
	var out struct{ Error, Code string }
	for _, p := range []string{"/api/overview", "/api/usage", "/api/alerts", "/api/backups", "/api/audit", "/api/task"} {
		r := e.do("GET", p, "", false)
		decode(t, r, &out)
		if r.StatusCode != 403 || out.Code != "2fa_required" {
			t.Fatalf("GET %s without two-factor: %d %+v", p, r.StatusCode, out)
		}
	}
	for _, p := range []string{"/api/pairs/1/stop", "/api/scale", "/api/maintenance/cleanup", "/api/backups", "/api/alerts/test"} {
		r := e.do("POST", p, `{"count":1}`, true)
		decode(t, r, &out)
		if r.StatusCode != 403 || out.Code != "2fa_required" {
			t.Fatalf("POST %s without two-factor: %d %+v", p, r.StatusCode, out)
		}
	}
	secret, _ := e.enroll(t) // setup and enable are allowed
	if r := e.do("GET", "/api/overview", "", false); r.StatusCode != 200 {
		t.Fatalf("overview after setup: %d", r.StatusCode)
	}
	// Turning it off is not allowed while it is required.
	e.advance(30 * time.Second)
	r := e.do("POST", "/api/2fa/disable", jsonBody(map[string]string{"password": "super-secret", "code": e.code(t, secret)}), true)
	r.Body.Close()
	if r.StatusCode != 403 || !e.app.hasTOTP(1) {
		t.Fatalf("disable while required: %d", r.StatusCode)
	}
	var me struct{ TwoFA struct{ Required bool } }
	decode(t, e.do("GET", "/api/me", "", false), &me)
	if !me.TwoFA.Required {
		t.Fatal("/api/me should say two-factor is required")
	}
}

// A code can only be spent once, also when two requests arrive at the same moment.
func TestTwoFactorCodeIsSpentOnce(t *testing.T) {
	e := newTwoFAServer(t, Config{})
	e.login(t)
	secret, recovery := e.enroll(t)
	e.advance(30 * time.Second)
	code := e.code(t, secret)

	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e.app.verifySecondFactor(1, code) {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("a TOTP code was accepted %d times", wins.Load())
	}
	wins.Store(0)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e.app.verifySecondFactor(1, recovery[3]) {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("a recovery code was accepted %d times", wins.Load())
	}
}

func TestTwoFactorOffFromTheCommandLine(t *testing.T) {
	e := newTwoFAServer(t, Config{})
	e.login(t)
	e.enroll(t)
	if err := turnOff2FA(e.app.db, "nobody"); err == nil {
		t.Fatal("an unknown user should be an error")
	}
	if err := userCmd(e.app.db, []string{"2fa-off", "admin"}); err != nil {
		t.Fatal(err)
	}
	if e.app.hasTOTP(1) || e.app.recoveryLeft(1) != 0 {
		t.Fatal("still on")
	}
	if err := userCmd(e.app.db, []string{"2fa-off"}); err == nil {
		t.Fatal("missing name accepted")
	}
	var n int
	_ = e.app.db.QueryRow(`SELECT COUNT(*) FROM audit WHERE action='2fa-off-cli'`).Scan(&n)
	if n != 1 {
		t.Fatal("not in the activity log")
	}
}

// Deleting a user takes the secret with it, and a backup copy for Telegram never holds it.
func TestTwoFactorSecretsStayOutOfTelegramBackups(t *testing.T) {
	tg := newTelegramStub(t)
	app := backupApp(t, tg)
	if err := setPassword(app.db, "admin", "super-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := app.beginTOTP(1); err != nil {
		t.Fatal(err)
	}
	secret, _ := app.pendingSecret(1)
	raw, _ := decodeSecret(secret)
	if _, err := app.enableTOTP(1, totpCode(raw, app.clock())); err != nil {
		t.Fatal(err)
	}
	info, err := app.backups.Run(t.Context(), time.Date(2026, 11, 24, 3, 30, 0, 0, time.UTC))
	if err != nil || info.Telegram != "sent" {
		t.Fatalf("backup: %+v %v", info, err)
	}
	tg.mu.Lock()
	var sent []byte
	for _, d := range tg.docs {
		sent = d
	}
	tg.mu.Unlock()
	safe := gunzipTo(t, sent)
	if count(t, safe, "totp") != 0 || count(t, safe, "recovery_codes") != 0 || count(t, safe, "users") != 0 {
		t.Fatal("two-factor secrets in the Telegram copy")
	}
	if bytes.Contains(readAll(t, safe), []byte(secret)) {
		t.Fatal("the secret text is in the Telegram copy")
	}
	// The copy on the server keeps them (it never leaves the server).
	full := gunzipTo(t, readBackup(t, app, info.Name))
	if count(t, full, "totp") != 1 || count(t, full, "recovery_codes") != recoveryCount {
		t.Fatal("the local backup lost the two-factor data")
	}
	// Deleting the user removes the secret (foreign keys).
	if err := userCmd(app.db, []string{"delete", "admin"}); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM totp`).Scan(&n)
	if n != 0 {
		t.Fatal("the secret outlived its user")
	}
}
