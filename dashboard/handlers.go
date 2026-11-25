package main

import (
	"context"
	"embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()

	web, _ := fs.Sub(webFS, "web")
	files := http.FileServerFS(web)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })

	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/login/2fa", a.handleLogin2FA)
	mux.HandleFunc("POST /api/logout", a.requireAuth(a.handleLogout))
	mux.HandleFunc("GET /api/me", a.requireAuth(a.handleMe))
	mux.HandleFunc("POST /api/password", a.requireAuth(a.handlePassword))
	mux.HandleFunc("POST /api/2fa/setup", a.requireAuth(a.handle2FASetup))
	mux.HandleFunc("POST /api/2fa/enable", a.requireAuth(a.handle2FAEnable))
	mux.HandleFunc("POST /api/2fa/disable", a.requireAuth(a.handle2FADisable))
	mux.HandleFunc("POST /api/2fa/recovery", a.requireAuth(a.handle2FARecovery))

	mux.HandleFunc("GET /api/overview", a.requireAuth(a.handleOverview))
	mux.HandleFunc("POST /api/pairs/{n}/{action}", a.requireAuth(a.handlePairAction))
	mux.HandleFunc("POST /api/pairs/{n}/cancel-run", a.requireAuth(a.handleCancelRun))
	mux.HandleFunc("POST /api/scale", a.requireAuth(a.handleScale))
	mux.HandleFunc("POST /api/maintenance/{op}", a.requireAuth(a.handleMaintenance))
	mux.HandleFunc("GET /api/task", a.requireAuth(a.handleTask))
	mux.HandleFunc("GET /api/task/stream", a.requireAuth(a.handleTaskStream))
	mux.HandleFunc("GET /api/logs/{service}", a.requireAuth(a.handleLogs))

	mux.HandleFunc("GET /api/usage", a.requireAuth(a.handleUsage))
	mux.HandleFunc("GET /api/usage.csv", a.requireAuth(a.handleUsageCSV))
	mux.HandleFunc("POST /api/usage/sync", a.requireAuth(a.handleUsageSync))
	mux.HandleFunc("GET /api/audit", a.requireAuth(a.handleAudit))
	mux.HandleFunc("GET /api/alerts", a.requireAuth(a.handleAlerts))
	mux.HandleFunc("POST /api/alerts/hide", a.requireAuth(a.handleAlertHide))
	mux.HandleFunc("POST /api/alerts/test", a.requireAuth(a.handleAlertTest))
	mux.HandleFunc("GET /api/backups", a.requireAuth(a.handleBackups))
	mux.HandleFunc("POST /api/backups", a.requireAuth(a.handleBackupNow))

	notFound := func(w http.ResponseWriter, r *http.Request) { jsonError(w, http.StatusNotFound, "not found") }
	mux.HandleFunc("GET /api/", notFound)
	mux.HandleFunc("POST /api/", notFound)
	return a.accessGuard(securityHeaders(mux))
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; "+
			"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			hd.Set("Cache-Control", "no-store")
		}
		h.ServeHTTP(w, r)
	})
}

// ---- auth -------------------------------------------------------------------------------

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	in.Username = strings.TrimSpace(in.Username)
	keys := []string{"ip:" + a.clientIP(r), "user:" + in.Username}
	for _, k := range keys {
		if d := a.limiter.wait(k); d > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(d.Seconds())))
			jsonError(w, http.StatusTooManyRequests, fmt.Sprintf("too many failed attempts, try again in %s", d))
			return
		}
	}
	id, ok := checkPassword(a.db, in.Username, in.Password)
	if !ok {
		for _, k := range keys {
			a.limiter.fail(k)
		}
		writeAudit(a.db, in.Username, "login-failed", a.auditWho(r), "")
		jsonError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	if a.hasTOTP(id) {
		// Right password, but a code is still needed. The failure counters are NOT reset
		// here: otherwise guessing codes would never be slowed down, because every right
		// password would start over with a clean slate.
		writeJSON(w, http.StatusOK, map[string]any{"needs2fa": true, "challenge": a.challenges.create(id, in.Username, a.clock())})
		return
	}
	for _, k := range keys {
		a.limiter.reset(k)
	}
	if err := a.startSession(w, r, id); err != nil {
		jsonError(w, http.StatusInternalServerError, "could not start session")
		return
	}
	writeAudit(a.db, in.Username, "login", a.auditWho(r), "ok")
	writeJSON(w, http.StatusOK, User{ID: id, Name: in.Username})
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	a.endSession(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request) {
	u := userOf(r)
	access := map[string]any{"enabled": a.access != nil}
	if id := accessOf(r); id != nil {
		access["email"] = id.Email
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u, "org": a.cfg.Org, "project": a.cfg.Project,
		"version": version, "tz": a.loc.String(), "usage": a.collector.Status(),
		"twofa":  map[string]any{"enabled": a.hasTOTP(u.ID), "recoveryLeft": a.recoveryLeft(u.ID), "required": a.cfg.Require2FA},
		"access": access})
}

func (a *App) handlePassword(w http.ResponseWriter, r *http.Request) {
	var in struct{ Current, New string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	u := userOf(r)
	if _, ok := checkPassword(a.db, u.Name, in.Current); !ok {
		jsonError(w, http.StatusForbidden, "current password is wrong")
		return
	}
	if err := setPassword(a.db, u.Name, in.New); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Sign out every other session of this user.
	if c, err := r.Cookie(cookieName); err == nil {
		_, _ = a.db.Exec(`DELETE FROM sessions WHERE user_id=? AND token_hash<>?`, u.ID, tokenHash(c.Value))
	}
	writeAudit(a.db, u.Name, "password-change", u.Name, "ok")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- runners ----------------------------------------------------------------------------

func (a *App) handleOverview(w http.ResponseWriter, r *http.Request) {
	ov := a.overview(r.Context())
	ov.Alerts = a.alerts.Active()
	writeJSON(w, http.StatusOK, ov)
}

func (a *App) findContainers(ctx context.Context) (map[string]Container, error) {
	list, err := a.docker.List(ctx)
	if err != nil {
		return nil, err
	}
	m := map[string]Container{}
	for _, c := range list {
		m[c.Service()] = c
	}
	return m, nil
}

// handlePairAction starts, stops or restarts a runner and its DinD sidecar together:
// the runner lives in the sidecar's network namespace, so restarting the sidecar alone
// would cut the runner off.
func (a *App) handlePairAction(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 || n > a.maxPairs() {
		jsonError(w, http.StatusBadRequest, "unknown runner")
		return
	}
	action := r.PathValue("action")
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	cs, err := a.findContainers(ctx)
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	runner, hasR := cs[fmt.Sprintf("runner-%d", n)]
	dind, hasD := cs[fmt.Sprintf("dind-%d", n)]
	if !hasR || !hasD {
		jsonError(w, http.StatusConflict, fmt.Sprintf("runner-%d does not exist yet; use Scale to create it", n))
		return
	}
	var steps []struct {
		c   Container
		act string
	}
	add := func(c Container, act string) {
		steps = append(steps, struct {
			c   Container
			act string
		}{c, act})
	}
	switch action {
	case "start":
		add(dind, "start")
		add(runner, "start")
	case "stop":
		add(runner, "stop")
		add(dind, "stop")
	case "restart":
		add(dind, "restart")
		add(runner, "restart")
	case "restart-runner":
		add(runner, "restart")
	default:
		jsonError(w, http.StatusBadRequest, "action must be start, stop, restart or restart-runner")
		return
	}
	target := fmt.Sprintf("runner-%d", n)
	for _, s := range steps {
		if s.act == "start" && s.c.State == "running" {
			continue
		}
		if s.act == "stop" && s.c.State != "running" && s.c.State != "restarting" {
			continue
		}
		if err := a.docker.Action(ctx, s.c.ID, s.act); err != nil {
			writeAudit(a.db, userOf(r).Name, action, target, err.Error())
			jsonError(w, http.StatusBadGateway, err.Error())
			return
		}
	}
	a.mu.Lock()
	a.ghAt = time.Time{} // refresh GitHub status on the next overview
	a.mu.Unlock()
	writeAudit(a.db, userOf(r).Name, action, target, "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "runner": target, "action": action})
}

func (a *App) handleScale(w http.ResponseWriter, r *http.Request) {
	var in struct{ Count int }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in); err != nil {
		jsonError(w, http.StatusBadRequest, "bad request")
		return
	}
	if in.Count < 1 || in.Count > a.maxPairs() {
		jsonError(w, http.StatusBadRequest, fmt.Sprintf("count must be between 1 and %d", a.maxPairs()))
		return
	}
	a.startTask(w, r, "scale", "scale", strconv.Itoa(in.Count))
}

func (a *App) handleMaintenance(w http.ResponseWriter, r *http.Request) {
	switch op := r.PathValue("op"); op {
	case "cleanup":
		// On a (nearly) full disk Docker needs room to work: give it the reserve.
		if free, err := a.reserve.freeBytes(); err == nil && free < reserveHigh {
			a.reserve.Release("disk cleanup on a nearly full disk")
		}
		a.startTask(w, r, "cleanup", "cleanup")
	case "update":
		a.startTask(w, r, "update", "update")
	default:
		jsonError(w, http.StatusBadRequest, "unknown operation")
	}
}

func (a *App) startTask(w http.ResponseWriter, r *http.Request, kind string, args ...string) {
	t, err := a.tasks.Start(userOf(r).Name, kind, args...)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errBusy) {
			code = http.StatusConflict
		}
		jsonError(w, code, err.Error())
		return
	}
	writeAudit(a.db, userOf(r).Name, kind+"-start", strings.Join(args, " "), "started")
	writeJSON(w, http.StatusAccepted, t.View(0))
}

func (a *App) handleTask(w http.ResponseWriter, r *http.Request) {
	t := a.tasks.Current()
	if t == nil {
		writeJSON(w, http.StatusOK, nil)
		return
	}
	writeJSON(w, http.StatusOK, t.View(maxTaskLines))
}

// sse prepares a Server-Sent Events response and returns a send function.
func sse(w http.ResponseWriter) (func(event string, data any) error, bool) {
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(event string, data any) error {
		b, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if event != "" {
			if _, err := fmt.Fprintf(w, "event: %s\n", event); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return err
		}
		return rc.Flush()
	}
	return send, rc.Flush() == nil
}

func (a *App) handleTaskStream(w http.ResponseWriter, r *http.Request) {
	t := a.tasks.Current()
	send, ok := sse(w)
	if !ok {
		return
	}
	if t == nil {
		_ = send("end", map[string]any{"ok": true, "none": true})
		return
	}
	past, ch, cancel := t.Subscribe()
	defer cancel()
	for _, l := range past {
		if send("", l) != nil {
			return
		}
	}
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			_ = http.NewResponseController(w).Flush()
		case l, open := <-ch:
			if !open {
				v := t.View(0)
				_ = send("end", map[string]any{"ok": v.OK, "error": v.Error})
				return
			}
			if send("", l) != nil {
				return
			}
		}
	}
}

// Runner pairs and the shared helper services of the stack (Docker Hub mirror, Actions cache server).
var serviceRe = regexp.MustCompile(`^((runner|dind)-[0-9]{1,2}|registry-mirror|cache-server)$`)

func (a *App) handleLogs(w http.ResponseWriter, r *http.Request) {
	svc := r.PathValue("service")
	if !serviceRe.MatchString(svc) {
		jsonError(w, http.StatusBadRequest, "unknown service")
		return
	}
	cs, err := a.findContainers(r.Context())
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	c, ok := cs[svc]
	if !ok {
		jsonError(w, http.StatusNotFound, svc+" has no container")
		return
	}
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	if tail <= 0 {
		tail = 300
	}
	tail = min(tail, 5000)
	follow := r.URL.Query().Get("follow") != "0"

	send, ok := sse(w)
	if !ok {
		return
	}
	_ = send("meta", map[string]any{"service": svc, "state": c.State, "id": c.ID[:min(12, len(c.ID))]})

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	lines := make(chan LogLine, 512)
	errc := make(chan error, 1)
	go func() {
		errc <- a.docker.Logs(ctx, c.ID, tail, follow, func(l LogLine) bool {
			select {
			case lines <- l:
				return true
			case <-ctx.Done():
				return false
			}
		})
		close(lines)
	}()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			_ = http.NewResponseController(w).Flush()
		case l, open := <-lines:
			if !open {
				msg := "stream ended"
				if err := <-errc; err != nil {
					msg = err.Error()
				}
				_ = send("end", map[string]string{"message": msg})
				return
			}
			if send("", l) != nil {
				return
			}
		}
	}
}

// ---- usage ------------------------------------------------------------------------------

func daysParam(r *http.Request) int {
	d, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if d <= 0 {
		d = 30
	}
	return min(d, 400)
}

func (a *App) handleUsage(w http.ResponseWriter, r *http.Request) {
	u, err := computeUsage(a.db, time.Now(), a.loc, daysParam(r), r.URL.Query().Get("hosted") == "1")
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sv, err := computeSavings(a.db, time.Now(), a.loc, a.cfg.HostedRate, a.cfg.USDToBDT)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"usage": u, "savings": sv, "collector": a.collector.Status()})
}

func (a *App) handleUsageCSV(w http.ResponseWriter, r *http.Request) {
	from := time.Now().AddDate(0, 0, -daysParam(r)).Unix()
	where := " AND self_hosted = 1"
	if r.URL.Query().Get("hosted") == "1" {
		where = ""
	}
	rows, err := a.db.Query(`SELECT `+jobCols+` FROM jobs WHERE started_at >= ?`+where+` ORDER BY started_at`, from)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jobs, err := scanJobs(rows)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="runner-usage.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"started", "completed", "repo", "workflow", "job", "runner", "conclusion", "self_hosted", "minutes", "url"})
	for _, j := range jobs {
		_ = cw.Write([]string{
			time.Unix(j.Started, 0).In(a.loc).Format(time.RFC3339), time.Unix(j.Completed, 0).In(a.loc).Format(time.RFC3339),
			j.Repo, j.Workflow, j.Job, j.Runner, j.Conclusion, strconv.FormatBool(j.SelfHosted),
			strconv.FormatFloat(j.Seconds/60, 'f', 2, 64), j.URL,
		})
	}
	cw.Flush()
}

func (a *App) handleUsageSync(w http.ResponseWriter, r *http.Request) {
	if !a.collector.enabled() {
		jsonError(w, http.StatusConflict, a.collector.Status().Reason)
		return
	}
	a.collector.Kick()
	writeJSON(w, http.StatusAccepted, a.collector.Status())
}

func (a *App) handleAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(`SELECT at, COALESCE(username,''), COALESCE(action,''), COALESCE(target,''), COALESCE(result,'')
		FROM audit ORDER BY id DESC LIMIT 300`)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	type entry struct {
		At     int64  `json:"at"`
		User   string `json:"user"`
		Action string `json:"action"`
		Target string `json:"target"`
		Result string `json:"result"`
	}
	out := []entry{}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.At, &e.User, &e.Action, &e.Target, &e.Result); err == nil {
			out = append(out, e)
		}
	}
	writeJSON(w, http.StatusOK, out)
}
