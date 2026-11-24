package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---- alerts ----------------------------------------------------------------------------

func (a *App) handleAlerts(w http.ResponseWriter, r *http.Request) {
	type entry struct {
		At    int64  `json:"at"`
		Key   string `json:"key"`
		Kind  string `json:"kind"`
		Title string `json:"title"`
		Text  string `json:"text"`
		Sent  string `json:"sent"`
		Error string `json:"error,omitempty"`
	}
	history := []entry{}
	rows, err := a.db.Query(`SELECT at, COALESCE(key,''), COALESCE(kind,''), COALESCE(title,''), COALESCE(text,''), COALESCE(sent,''), COALESCE(error,'')
		FROM alerts ORDER BY id DESC LIMIT 100`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var e entry
			if rows.Scan(&e.At, &e.Key, &e.Kind, &e.Title, &e.Text, &e.Sent, &e.Error) == nil {
				history = append(history, e)
			}
		}
	}
	c := a.cfg.Alerts
	writeJSON(w, http.StatusOK, map[string]any{
		"channels": a.alerts.Channels(),
		"settings": map[string]any{
			"diskPercent": c.DiskPercent, "memPercent": c.MemPercent, "memMinutes": int(c.MemFor.Minutes()), "offlineMinutes": int(c.OfflineFor.Minutes()), "stuckHours": c.StuckAfter.Hours(),
			"failStreak": c.FailStreak, "failWindowHours": int(c.FailWindow.Hours()), "repeatHours": int(c.Repeat.Hours()),
			"resolved": c.Resolved,
		},
		"active":  a.alerts.Active(),
		"history": history,
	})
}

// handleAlertHide hides one alert's banner for 24 hours (or shows it again with hours=0).
func (a *App) handleAlertHide(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Key   string `json:"key"`
		Hours int    `json:"hours"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || in.Key == "" || in.Hours < 0 || in.Hours > 24*30 {
		jsonError(w, http.StatusBadRequest, "key and hours (0-720) are required")
		return
	}
	if in.Hours == 0 {
		_, _ = a.db.Exec(`DELETE FROM kv WHERE key=?`, hideKeyPrefix+in.Key)
	} else if !a.alerts.Hide(in.Key, time.Duration(in.Hours)*time.Hour) {
		jsonError(w, http.StatusNotFound, "that alert is no longer active")
		return
	}
	writeAudit(a.db, userOf(r).Name, "alert-hide", in.Key, fmt.Sprintf("%dh", in.Hours))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *App) handleAlertTest(w http.ResponseWriter, r *http.Request) {
	if len(a.alerts.Channels()) == 0 {
		jsonError(w, http.StatusConflict, "no channel configured: set TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID, DISCORD_WEBHOOK_URL or ALERT_WEBHOOK_URL in .env and restart the dashboard")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	results := map[string]string{}
	okAll := true
	for _, res := range a.alerts.Test(ctx) {
		if res.Err != nil {
			results[res.Channel] = res.Err.Error()
			okAll = false
		} else {
			results[res.Channel] = "ok"
		}
	}
	writeAudit(a.db, userOf(r).Name, "alert-test", strings.Join(a.alerts.Channels(), ","), fmt.Sprint(okAll))
	code := http.StatusOK
	if !okAll {
		code = http.StatusBadGateway
	}
	writeJSON(w, code, map[string]any{"ok": okAll, "results": results})
}

// ---- backups ---------------------------------------------------------------------------

func (a *App) handleBackups(w http.ResponseWriter, r *http.Request) {
	last := map[string]any{}
	if parts := strings.SplitN(kvGet(a.db, "backup:last"), "|", 3); len(parts) == 3 {
		if at, err := strconv.ParseInt(parts[0], 10, 64); err == nil {
			last = map[string]any{"at": at, "name": parts[1], "telegram": parts[2]}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": a.cfg.BackupAt != "off", "at": a.cfg.BackupAt, "keep": a.cfg.BackupKeep,
		"telegram": a.alerts.n.telegramOn(), "last": last, "list": a.backups.List(),
	})
}

func (a *App) handleBackupNow(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	info, err := a.backups.Run(ctx, time.Now())
	if err != nil {
		writeAudit(a.db, userOf(r).Name, "backup", "", err.Error())
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAudit(a.db, userOf(r).Name, "backup", info.Name, "ok")
	writeJSON(w, http.StatusOK, info)
}

// ---- cancel a run ---------------------------------------------------------------------

// handleCancelRun cancels the GitHub Actions run whose job is on this runner. A normal cancel
// lets always() steps run; force skips them, for a run that does not react.
func (a *App) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 || n > a.maxPairs() {
		jsonError(w, http.StatusBadRequest, "unknown runner")
		return
	}
	var in struct{ Force bool }
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in)
	if a.cfg.Org == "" || a.cfg.CancelToken == "" {
		jsonError(w, http.StatusConflict, "set ORG_NAME and a token with Actions: read and write (CANCEL_TOKEN) in .env to cancel runs")
		return
	}
	runner := fmt.Sprintf("runner-%d", n)
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	repos, err := a.gh.Repos(ctx, a.cfg.Org, a.cfg.CancelToken)
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	names := make([]string, 0, len(repos))
	for _, r := range repos {
		names = append(names, r.Name)
	}
	job, err := a.gh.RunningOn(ctx, a.cfg.Org, a.cfg.CancelToken, runner, names)
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	if job == nil {
		jsonError(w, http.StatusNotFound, "GitHub shows no job running on "+runner+" (it may just have finished)")
		return
	}
	target := fmt.Sprintf("%s → %s run %d (%s)", runner, job.Repo, job.RunID, job.Name)
	code, msg, err := a.gh.CancelRun(ctx, a.cfg.Org, job.Repo, a.cfg.CancelToken, job.RunID, in.Force)
	if err != nil {
		writeAudit(a.db, userOf(r).Name, "cancel-run", target, err.Error())
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	switch {
	case code == http.StatusAccepted:
		action := "cancel-run"
		if in.Force {
			action = "force-cancel-run"
		}
		writeAudit(a.db, userOf(r).Name, action, target, "ok")
		a.mu.Lock()
		a.ghAt = time.Time{}
		a.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "repo": job.Repo, "runId": job.RunID, "job": job.Name, "force": in.Force, "url": job.URL})
	case code == http.StatusForbidden || code == http.StatusNotFound || code == http.StatusUnauthorized:
		writeAudit(a.db, userOf(r).Name, "cancel-run", target, fmt.Sprintf("HTTP %d %s", code, msg))
		jsonError(w, http.StatusBadGateway, fmt.Sprintf("GitHub refused (HTTP %d: %s). The token needs Actions: Read and write on %s (CANCEL_TOKEN).", code, msg, job.Repo))
	default:
		writeAudit(a.db, userOf(r).Name, "cancel-run", target, fmt.Sprintf("HTTP %d %s", code, msg))
		jsonError(w, http.StatusBadGateway, fmt.Sprintf("GitHub answered HTTP %d: %s", code, msg))
	}
}
