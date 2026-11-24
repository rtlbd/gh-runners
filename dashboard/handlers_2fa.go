package main

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// auditWho is what the activity log records about the origin of a request: the address,
// and who Cloudflare Access let in when it is on.
func (a *App) auditWho(r *http.Request) string {
	who := a.clientIP(r)
	if id := accessOf(r); id != nil && id.Email != "" {
		who += " · " + id.Email
	}
	return who
}

// ---- sign-in, second step --------------------------------------------------------------------

// handleLogin2FA completes a sign-in whose password was already right.
func (a *App) handleLogin2FA(w http.ResponseWriter, r *http.Request) {
	var in struct{ Challenge, Code string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	ch, ok := a.challenges.get(in.Challenge, a.clock())
	if !ok {
		jsonError(w, http.StatusUnauthorized, "this sign-in expired, start again")
		return
	}
	keys := []string{"ip:" + a.clientIP(r), "user:" + ch.name}
	for _, k := range keys {
		if d := a.limiter.wait(k); d > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(d.Seconds())))
			jsonError(w, http.StatusTooManyRequests, "too many failed attempts, try again in "+d.String())
			return
		}
	}
	if !a.verifySecondFactor(ch.userID, in.Code) {
		for _, k := range keys {
			a.limiter.fail(k)
		}
		a.challenges.fail(in.Challenge)
		writeAudit(a.db, ch.name, "login-2fa-failed", a.auditWho(r), "")
		jsonError(w, http.StatusUnauthorized, "that code is not right")
		return
	}
	a.challenges.done(in.Challenge)
	for _, k := range keys {
		a.limiter.reset(k)
	}
	if err := a.startSession(w, r, ch.userID); err != nil {
		jsonError(w, http.StatusInternalServerError, "could not start session")
		return
	}
	writeAudit(a.db, ch.name, "login", a.auditWho(r), "ok, two-factor")
	writeJSON(w, http.StatusOK, User{ID: ch.userID, Name: ch.name})
}

// ---- two-factor settings (signed in) -------------------------------------------------------------

// confirmPassword checks the signed-in user's password for an account change. A wrong
// password counts towards the same lock-out as at sign-in.
func (a *App) confirmPassword(w http.ResponseWriter, u *User, password string) bool {
	key := "user:" + u.Name
	if d := a.limiter.wait(key); d > 0 {
		jsonError(w, http.StatusTooManyRequests, "too many failed attempts, try again in "+d.String())
		return false
	}
	if _, ok := checkPassword(a.db, u.Name, password); !ok {
		a.limiter.fail(key)
		jsonError(w, http.StatusForbidden, "password is wrong")
		return false
	}
	return true
}

func (a *App) totpIssuer() string {
	if a.cfg.TOTPIssuer != "" {
		return a.cfg.TOTPIssuer
	}
	return "Runner Dashboard"
}

// handle2FASetup starts the setup: a new secret, shown as a QR code and as text. It is not
// active until handle2FAEnable has seen a right code.
func (a *App) handle2FASetup(w http.ResponseWriter, r *http.Request) {
	var in struct{ Password string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	u := userOf(r)
	if !a.confirmPassword(w, u, in.Password) {
		return
	}
	secret, err := a.beginTOTP(u.ID)
	if err == errAlreadyOn {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not start the setup")
		return
	}
	uri := totpURI(a.totpIssuer(), u.Name, secret)
	rows, err := qrRows(uri)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not draw the QR code")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"secret": groupSecret(secret), "uri": uri, "qr": rows})
}

// handle2FAEnable turns two-factor sign-in on and returns the recovery codes (shown once).
func (a *App) handle2FAEnable(w http.ResponseWriter, r *http.Request) {
	var in struct{ Code string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	u := userOf(r)
	key := "user:" + u.Name
	if d := a.limiter.wait(key); d > 0 {
		jsonError(w, http.StatusTooManyRequests, "too many failed attempts, try again in "+d.String())
		return
	}
	codes, err := a.enableTOTP(u.ID, in.Code)
	switch err {
	case nil:
	case errNoSetup:
		jsonError(w, http.StatusConflict, err.Error())
		return
	case errBadCode:
		a.limiter.fail(key)
		jsonError(w, http.StatusBadRequest, "that code is not right; check that the clock of your phone is correct")
		return
	default:
		jsonError(w, http.StatusInternalServerError, "could not turn it on")
		return
	}
	writeAudit(a.db, u.Name, "2fa-enable", u.Name, "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recovery": codes})
}

// secondFactorOK checks password and a current code for a sensitive change.
func (a *App) secondFactorOK(w http.ResponseWriter, u *User, password, code string) bool {
	if !a.confirmPassword(w, u, password) {
		return false
	}
	if !a.verifySecondFactor(u.ID, code) {
		a.limiter.fail("user:" + u.Name)
		jsonError(w, http.StatusForbidden, "that code is not right")
		return false
	}
	return true
}

func (a *App) handle2FADisable(w http.ResponseWriter, r *http.Request) {
	var in struct{ Password, Code string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	u := userOf(r)
	if a.cfg.Require2FA {
		jsonError(w, http.StatusForbidden, "two-factor sign-in is required by the administrator (REQUIRE_2FA)")
		return
	}
	if !a.hasTOTP(u.ID) {
		jsonError(w, http.StatusConflict, "two-factor sign-in is not on")
		return
	}
	if !a.secondFactorOK(w, u, in.Password, in.Code) {
		return
	}
	a.disableTOTP(u.ID)
	writeAudit(a.db, u.Name, "2fa-disable", u.Name, "ok")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handle2FARecovery replaces the recovery codes: the old ones stop working.
func (a *App) handle2FARecovery(w http.ResponseWriter, r *http.Request) {
	var in struct{ Password, Code string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	u := userOf(r)
	if !a.hasTOTP(u.ID) {
		jsonError(w, http.StatusConflict, "two-factor sign-in is not on")
		return
	}
	if !a.secondFactorOK(w, u, in.Password, in.Code) {
		return
	}
	codes, err := a.regenerateRecovery(u.ID)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "could not make new codes")
		return
	}
	writeAudit(a.db, u.Name, "2fa-recovery-codes", u.Name, "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recovery": codes})
}
