package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238 defines TOTP with HMAC-SHA1, which every authenticator app supports
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"
)

// Two-factor sign-in with time-based one-time passwords (RFC 6238, HMAC-SHA1, 6 digits,
// 30 seconds: what Google Authenticator, Microsoft Authenticator, Authy, 1Password and the
// like all understand), plus one-time recovery codes for a lost phone.

const (
	totpPeriod    = 30
	totpWindow    = 1 // accept the previous and the next 30-second step: clocks drift
	recoveryCount = 10
	challengeTTL  = 5 * time.Minute
	challengeMax  = 5 // wrong codes per sign-in attempt
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// hotp is RFC 4226: a 6-digit code for a counter.
func hotp(secret []byte, counter uint64) string {
	mac := hmac.New(sha1.New, secret)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%1_000_000)
}

func totpStep(t time.Time) int64 { return t.Unix() / totpPeriod }

// totpCode is the code an authenticator shows at time t.
func totpCode(secret []byte, t time.Time) string { return hotp(secret, uint64(totpStep(t))) }

// normalizeCode drops the spaces and dashes people type.
func normalizeCode(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '\t' {
			return -1
		}
		return r
	}, s)
}

func isTOTPFormat(s string) bool {
	if len(s) != 6 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// verifyTOTP reports whether code is valid at time now and for which 30-second step.
// The comparison takes the same time whatever digits match.
func verifyTOTP(secret []byte, code string, now time.Time) (int64, bool) {
	code = normalizeCode(code)
	if !isTOTPFormat(code) {
		return 0, false
	}
	var matched int64
	found := 0
	for d := -totpWindow; d <= totpWindow; d++ {
		step := totpStep(now) + int64(d)
		if step < 0 {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(code), []byte(hotp(secret, uint64(step)))) == 1 {
			matched, found = step, 1
		}
	}
	return matched, found == 1
}

func newSecret() (raw []byte, text string, err error) {
	raw = make([]byte, 20) // 160 bits, the size RFC 4226 recommends
	if _, err = rand.Read(raw); err != nil {
		return nil, "", err
	}
	return raw, b32.EncodeToString(raw), nil
}

func decodeSecret(s string) ([]byte, error) {
	s = strings.ToUpper(strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '=' {
			return -1
		}
		return r
	}, s))
	return b32.DecodeString(s)
}

// groupSecret formats a secret for typing: "ABCD EFGH ...".
func groupSecret(s string) string {
	var parts []string
	for len(s) > 4 {
		parts = append(parts, s[:4])
		s = s[4:]
	}
	return strings.Join(append(parts, s), " ")
}

func qEscape(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

// totpURI is the otpauth:// link an authenticator app reads (from the QR code, or by tapping it on the phone).
func totpURI(issuer, account, secret string) string {
	return fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&algorithm=SHA1&digits=6&period=%d",
		url.PathEscape(issuer), url.PathEscape(account), secret, qEscape(issuer), totpPeriod)
}

// qrRows draws text as a QR code: one string of 0 and 1 per row, without the quiet zone.
func qrRows(text string) ([]string, error) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return nil, err
	}
	rows := make([]string, c.Size)
	for y := 0; y < c.Size; y++ {
		var b strings.Builder
		for x := 0; x < c.Size; x++ {
			if c.Black(x, y) {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		}
		rows[y] = b.String()
	}
	return rows, nil
}

// ---- recovery codes ----------------------------------------------------------------------

// No 0/o and 1/l: they are read out loud and copied from paper.
const recoveryAlphabet = "abcdefghijkmnpqrstuvwxyz23456789"

func newRecoveryCode() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 0, 11)
	for i, x := range b {
		if i == 5 {
			out = append(out, '-')
		}
		out = append(out, recoveryAlphabet[int(x)%len(recoveryAlphabet)]) // 256 is a multiple of 32: no bias
	}
	return string(out), nil
}

func normalizeRecovery(s string) string { return strings.ToLower(normalizeCode(s)) }

func recoveryHash(code string) string {
	h := sha256.Sum256([]byte(normalizeRecovery(code)))
	return hex.EncodeToString(h[:])
}

// ---- storage -----------------------------------------------------------------------------

func (a *App) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *App) hasTOTP(userID int64) bool {
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM totp WHERE user_id=? AND enabled=1`, userID).Scan(&n)
	return n > 0
}

func (a *App) recoveryLeft(userID int64) int {
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM recovery_codes WHERE user_id=? AND used_at IS NULL`, userID).Scan(&n)
	return n
}

var errAlreadyOn = errors.New("two-factor sign-in is already on")
var errNoSetup = errors.New("start the setup first")

// beginTOTP stores a new, not yet confirmed secret. Calling it again replaces the pending one.
func (a *App) beginTOTP(userID int64) (string, error) {
	if a.hasTOTP(userID) {
		return "", errAlreadyOn
	}
	_, text, err := newSecret()
	if err != nil {
		return "", err
	}
	_, err = a.db.Exec(`INSERT INTO totp(user_id,secret,enabled,last_step,created_at) VALUES(?,?,0,0,?)
		ON CONFLICT(user_id) DO UPDATE SET secret=excluded.secret, enabled=0, last_step=0, created_at=excluded.created_at`,
		userID, text, a.clock().Unix())
	return text, err
}

// pendingSecret returns the secret of a setup that is not confirmed yet.
func (a *App) pendingSecret(userID int64) (string, bool) {
	var s string
	if a.db.QueryRow(`SELECT secret FROM totp WHERE user_id=? AND enabled=0`, userID).Scan(&s) != nil {
		return "", false
	}
	return s, true
}

func newRecoveryCodes() (plain, hashes []string, err error) {
	for i := 0; i < recoveryCount; i++ {
		c, err := newRecoveryCode()
		if err != nil {
			return nil, nil, err
		}
		plain, hashes = append(plain, c), append(hashes, recoveryHash(c))
	}
	return plain, hashes, nil
}

func (a *App) replaceRecovery(tx *sql.Tx, userID int64) ([]string, error) {
	plain, hashes, err := newRecoveryCodes()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM recovery_codes WHERE user_id=?`, userID); err != nil {
		return nil, err
	}
	for _, h := range hashes {
		if _, err := tx.Exec(`INSERT INTO recovery_codes(user_id,code_hash) VALUES(?,?)`, userID, h); err != nil {
			return nil, err
		}
	}
	return plain, nil
}

// enableTOTP turns two-factor sign-in on once the user proves the app shows the right code.
// It returns the recovery codes, which are shown once.
func (a *App) enableTOTP(userID int64, code string) ([]string, error) {
	text, ok := a.pendingSecret(userID)
	if !ok {
		return nil, errNoSetup
	}
	secret, err := decodeSecret(text)
	if err != nil {
		return nil, err
	}
	step, ok := verifyTOTP(secret, code, a.clock())
	if !ok {
		return nil, errBadCode
	}
	tx, err := a.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE totp SET enabled=1, last_step=? WHERE user_id=? AND enabled=0`, step, userID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, errNoSetup
	}
	plain, err := a.replaceRecovery(tx, userID)
	if err != nil {
		return nil, err
	}
	return plain, tx.Commit()
}

var errBadCode = errors.New("that code is not right")

// verifySecondFactor checks a code from the authenticator app or a recovery code. A code
// is good once: a TOTP code for a step that was already used is refused, and a recovery
// code is crossed off. Both updates are single statements, so two requests racing with the
// same code cannot both succeed.
func (a *App) verifySecondFactor(userID int64, code string) bool {
	code = normalizeCode(code)
	if isTOTPFormat(code) {
		var text string
		if a.db.QueryRow(`SELECT secret FROM totp WHERE user_id=? AND enabled=1`, userID).Scan(&text) != nil {
			return false
		}
		secret, err := decodeSecret(text)
		if err != nil {
			return false
		}
		step, ok := verifyTOTP(secret, code, a.clock())
		if !ok {
			return false
		}
		res, err := a.db.Exec(`UPDATE totp SET last_step=? WHERE user_id=? AND enabled=1 AND last_step < ?`, step, userID, step)
		if err != nil {
			return false
		}
		n, _ := res.RowsAffected()
		return n == 1
	}
	if len(normalizeRecovery(code)) != 10 {
		return false
	}
	res, err := a.db.Exec(`UPDATE recovery_codes SET used_at=? WHERE user_id=? AND code_hash=? AND used_at IS NULL`,
		a.clock().Unix(), userID, recoveryHash(code))
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// regenerateRecovery replaces the recovery codes (the old ones stop working).
func (a *App) regenerateRecovery(userID int64) ([]string, error) {
	tx, err := a.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	plain, err := a.replaceRecovery(tx, userID)
	if err != nil {
		return nil, err
	}
	return plain, tx.Commit()
}

// disableTOTP removes the secret and the recovery codes.
func (a *App) disableTOTP(userID int64) {
	_, _ = a.db.Exec(`DELETE FROM recovery_codes WHERE user_id=?`, userID)
	_, _ = a.db.Exec(`DELETE FROM totp WHERE user_id=?`, userID)
}

// ---- the step between password and code ------------------------------------------------------

type challenge struct {
	userID  int64
	name    string
	expires time.Time
	tries   int
}

// challenges are passwords that were right but still need a code. They live in memory:
// a restart just means signing in again.
type challenges struct {
	mu sync.Mutex
	m  map[string]*challenge
}

func newChallenges() *challenges { return &challenges{m: map[string]*challenge{}} }

func (c *challenges) create(userID int64, name string, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, ch := range c.m {
		if now.After(ch.expires) {
			delete(c.m, k)
		}
	}
	if len(c.m) >= 1000 { // someone is spraying passwords: do not grow without limit
		for k := range c.m {
			delete(c.m, k)
			break
		}
	}
	tok := newToken()
	c.m[tok] = &challenge{userID: userID, name: name, expires: now.Add(challengeTTL)}
	return tok
}

func (c *challenges) get(tok string, now time.Time) (challenge, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := c.m[tok]
	if ch == nil || now.After(ch.expires) {
		delete(c.m, tok)
		return challenge{}, false
	}
	return *ch, true
}

// fail counts a wrong code and ends the attempt after challengeMax of them.
func (c *challenges) fail(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch := c.m[tok]; ch != nil {
		if ch.tries++; ch.tries >= challengeMax {
			delete(c.m, tok)
		}
	}
}

func (c *challenges) done(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, tok)
}

// turnOff2FA is the way back in when the phone and the recovery codes are both gone:
// it needs shell access to the server (`./run.sh dashboard 2fa-off NAME`).
func turnOff2FA(db *sql.DB, name string) error {
	var id int64
	if err := db.QueryRow(`SELECT id FROM users WHERE username=?`, name).Scan(&id); err != nil {
		return fmt.Errorf("no user %q", name)
	}
	_, _ = db.Exec(`DELETE FROM recovery_codes WHERE user_id=?`, id)
	if _, err := db.Exec(`DELETE FROM totp WHERE user_id=?`, id); err != nil {
		return err
	}
	// Whoever held a session before keeps it; the next sign-in needs the password only.
	writeAudit(db, name, "2fa-off-cli", name, "ok")
	fmt.Printf("two-factor sign-in turned off for %q\n", name)
	return nil
}
