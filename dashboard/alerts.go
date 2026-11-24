package main

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// An alert is a problem that is either present or not. A condition has to hold for a while
// before it is reported (a runner is down for a moment between jobs) and has to be gone for
// a while before it is called resolved, so a flapping condition does not send a message
// every minute. Things that just happen (an OOM kill) are events instead.

// Cond is a problem that exists right now.
type Cond struct {
	Title string
	Text  string
	For   time.Duration // how long it must hold before it is reported
}

type alertState struct {
	Key, Title, Text                     string
	Since, LastActive, FiredAt, LastSent time.Time
}

// ActiveAlert is a reported problem that has not been resolved.
type ActiveAlert struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Text  string `json:"text"`
	Since int64  `json:"since"`
	// HiddenUntil (unix seconds): the banner is hidden until then; the alert itself is unchanged.
	HiddenUntil int64 `json:"hiddenUntil,omitempty"`
}

const hideKeyPrefix = "alert:hide:"

// Hide hides the dashboard banner for an active alert for d. It does not touch the messages
// sent to Telegram, Discord or the webhook. It reports false when no such alert is active.
func (al *Alerts) Hide(key string, d time.Duration) bool {
	if !al.isFired(key) {
		return false
	}
	kvSet(al.app.db, hideKeyPrefix+key, fmt.Sprint(al.now().Add(d).Unix()))
	return true
}

// resolveGrace is how long a problem has to be gone before it counts as resolved.
const resolveGrace = 2 * time.Minute

type Alerts struct {
	app *App
	n   *Notifier
	cfg AlertConfig
	now func() time.Time

	mu       sync.Mutex
	state    map[string]*alertState
	cooldown map[string]time.Time
	lastOOM  int64 // nanoseconds of the newest OOM event already reported
}

func newAlerts(app *App, cfg AlertConfig) *Alerts {
	al := &Alerts{app: app, n: newNotifier(cfg), cfg: cfg, now: time.Now,
		state: map[string]*alertState{}, cooldown: map[string]time.Time{}}
	rows, err := app.db.Query(`SELECT key, COALESCE(title,''), COALESCE(text,''), since, last_active, fired_at, last_sent FROM alert_state`)
	if err != nil {
		return al
	}
	defer rows.Close()
	for rows.Next() {
		var st alertState
		var since, active, fired, sent int64
		if rows.Scan(&st.Key, &st.Title, &st.Text, &since, &active, &fired, &sent) == nil {
			st.Since, st.LastActive = time.Unix(since, 0), time.Unix(active, 0)
			if fired > 0 {
				st.FiredAt = time.Unix(fired, 0)
			}
			if sent > 0 {
				st.LastSent = time.Unix(sent, 0)
			}
			al.state[st.Key] = &st
		}
	}
	return al
}

func (al *Alerts) save(st *alertState) {
	_, _ = al.app.db.Exec(`INSERT INTO alert_state(key,title,text,since,last_active,fired_at,last_sent) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET title=excluded.title, text=excluded.text, last_active=excluded.last_active,
		fired_at=excluded.fired_at, last_sent=excluded.last_sent`,
		st.Key, st.Title, st.Text, st.Since.Unix(), st.LastActive.Unix(), unixOrZero(st.FiredAt), unixOrZero(st.LastSent))
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func (al *Alerts) drop(key string) {
	delete(al.state, key)
	_, _ = al.app.db.Exec(`DELETE FROM alert_state WHERE key=?`, key)
	_, _ = al.app.db.Exec(`DELETE FROM kv WHERE key=?`, hideKeyPrefix+key) // a problem that comes back shows again
}

// Channels lists where messages go (possibly none: alerts then only show in the dashboard).
func (al *Alerts) Channels() []string {
	if c := al.n.Channels(); c != nil {
		return c
	}
	return []string{} // JSON [] not null: the page reads .length
}

func (al *Alerts) isFired(key string) bool {
	al.mu.Lock()
	defer al.mu.Unlock()
	st := al.state[key]
	return st != nil && !st.FiredAt.IsZero()
}

// Active lists the problems that have been reported and are still there.
func (al *Alerts) Active() []ActiveAlert {
	al.mu.Lock()
	defer al.mu.Unlock()
	out := []ActiveAlert{}
	for _, st := range al.state {
		if !st.FiredAt.IsZero() {
			out = append(out, ActiveAlert{Key: st.Key, Title: st.Title, Text: st.Text, Since: st.FiredAt.Unix(), HiddenUntil: al.hiddenUntil(st.Key)})
		}
	}
	sort.Slice(out, func(i, k int) bool {
		return out[i].Since < out[k].Since || (out[i].Since == out[k].Since && out[i].Key < out[k].Key)
	})
	return out
}

// Apply compares the problems that exist now with the ones it knows about, and sends a
// message when one has held long enough, is still there after the repeat interval, or is gone.
func (al *Alerts) Apply(ctx context.Context, conds map[string]Cond) {
	now := al.now()
	type out struct {
		kind, key, title, text string
	}
	var send []out

	al.mu.Lock()
	for key, c := range conds {
		st := al.state[key]
		if st == nil {
			st = &alertState{Key: key, Since: now}
			al.state[key] = st
		}
		st.Title, st.Text, st.LastActive = c.Title, c.Text, now
		switch {
		case st.FiredAt.IsZero() && now.Sub(st.Since) >= c.For:
			st.FiredAt, st.LastSent = now, now
			send = append(send, out{"alert", key, c.Title, c.Text})
		case !st.FiredAt.IsZero() && al.cfg.Repeat > 0 && now.Sub(latest(st.LastSent, st.FiredAt)) >= al.cfg.Repeat:
			st.LastSent = now
			send = append(send, out{"alert", key, c.Title + " (still)", c.Text})
		}
		al.save(st)
	}
	for key, st := range al.state {
		if _, ok := conds[key]; ok {
			continue
		}
		switch {
		case st.FiredAt.IsZero():
			al.drop(key) // it never lasted long enough to be reported
		case now.Sub(st.LastActive) >= resolveGrace:
			if al.cfg.Resolved {
				send = append(send, out{"resolved", key, "Resolved: " + st.Title, resolvedText(st, now)})
			}
			al.drop(key)
		}
	}
	al.mu.Unlock()

	for _, m := range send {
		al.deliver(ctx, m.kind, m.key, m.title, m.text)
	}
}

func resolvedText(st *alertState, now time.Time) string {
	return "It was reported " + fmtDur(now.Sub(st.FiredAt)) + " ago and is gone now."
}

// Event reports something that just happened. The same key is reported at most once per cooldown.
func (al *Alerts) Event(ctx context.Context, key, title, text string, cooldown time.Duration) {
	now := al.now()
	al.mu.Lock()
	if last, ok := al.cooldown[key]; ok && now.Sub(last) < cooldown {
		al.mu.Unlock()
		return
	}
	al.cooldown[key] = now
	al.mu.Unlock()
	al.deliver(ctx, "event", key, title, text)
}

// Test sends a message to every channel and returns what happened to each.
func (al *Alerts) Test(ctx context.Context) []ChannelResult {
	rs := al.n.Send(ctx, Message{Kind: "test", Key: "test", Title: "Test alert from the runner dashboard",
		Text: "If you can read this, alerts reach this channel.", At: al.now()})
	al.recordHistory("test", "test", "Test alert", "", rs)
	return rs
}

func (al *Alerts) deliver(ctx context.Context, kind, key, title, text string) {
	rs := al.n.Send(ctx, Message{Kind: kind, Key: key, Title: title, Text: text, At: al.now()})
	al.recordHistory(kind, key, title, text, rs)
}

func (al *Alerts) recordHistory(kind, key, title, text string, rs []ChannelResult) {
	var sent, errs []string
	for _, r := range rs {
		if r.Err == nil {
			sent = append(sent, r.Channel)
		} else {
			errs = append(errs, r.Channel+": "+r.Err.Error())
			log.Printf("alert %q not delivered to %s: %v", key, r.Channel, r.Err)
		}
	}
	_, _ = al.app.db.Exec(`INSERT INTO alerts(at,key,kind,title,text,sent,error) VALUES(?,?,?,?,?,?,?)`,
		al.now().Unix(), key, kind, title, text, strings.Join(sent, ","), strings.Join(errs, "; "))
	_, _ = al.app.db.Exec(`DELETE FROM alerts WHERE id NOT IN (SELECT id FROM alerts ORDER BY id DESC LIMIT 500)`)
}

// ---- what is checked -----------------------------------------------------------------

func fmtDur(d time.Duration) string {
	d = d.Round(time.Minute)
	if d < time.Minute {
		return "under a minute"
	}
	h, m := int(d.Hours()), int(d.Minutes())%60
	switch {
	case h == 0:
		return fmt.Sprintf("%dm", m)
	case m == 0:
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

func humanBytes(b int64) string {
	const g = 1 << 30
	if b >= g {
		return fmt.Sprintf("%.1f GB", float64(b)/g)
	}
	return fmt.Sprintf("%d MB", b>>20)
}

// conditions lists the problems visible in an overview and in the job history.
func (al *Alerts) conditions(ov *Overview) map[string]Cond {
	c := map[string]Cond{}
	cfg := al.cfg
	now := al.now()
	maintenance := ov.Task != nil && !ov.Task.Done // scale, cleanup and update restart runners on purpose

	for _, p := range ov.Pairs {
		if !p.Configured || maintenance {
			continue
		}
		switch p.State {
		case "stopped", "absent", "restarting":
			c[fmt.Sprintf("runner:%d:down", p.N)] = Cond{
				Title: p.Name + " is not running",
				Text:  fmt.Sprintf("State: %s. It should be running (RUNNERS=%d). Start it in the dashboard (Runners) or check `./run.sh logs`.", p.State, ov.Summary.Configured),
				For:   cfg.OfflineFor,
			}
		default:
			if ov.GitHubError == "" && (p.GitHub == nil || p.GitHub.Status != "online") {
				why := "GitHub shows it offline"
				if p.GitHub == nil {
					why = "GitHub does not list it"
				}
				c[fmt.Sprintf("runner:%d:github", p.N)] = Cond{
					Title: p.Name + " is not connected to GitHub",
					Text:  "The container is running but " + why + ". Jobs cannot start on it. Try Re-register in the dashboard.",
					For:   cfg.OfflineFor,
				}
			}
		}
		if cfg.StuckAfter > 0 && p.State == "busy" && p.Job != nil && p.Job.Current != "" && !p.Job.CurrentFrom.IsZero() {
			if run := now.Sub(p.Job.CurrentFrom); run >= cfg.StuckAfter {
				c[fmt.Sprintf("runner:%d:stuck", p.N)] = Cond{
					Title: fmt.Sprintf("%s has been busy for %s", p.Name, fmtDur(run)),
					Text:  fmt.Sprintf("Job %q started %s ago (limit %s). Use Cancel run in the dashboard (Runners), or restart the runner.", p.Job.Current, fmtDur(run), fmtDur(cfg.StuckAfter)),
				}
			}
		}
	}

	if h := ov.Host; cfg.DiskPercent > 0 && h.DiskTotal > 0 {
		used := 100 * float64(h.DiskTotal-h.DiskFree) / float64(h.DiskTotal)
		thr := float64(cfg.DiskPercent)
		if used >= thr || (al.isFired("disk:high") && used >= thr-5) { // 5 points of hysteresis
			c["disk:high"] = Cond{
				Title: fmt.Sprintf("Docker disk is %.0f%% full", used),
				Text: fmt.Sprintf("%s free of %s. Run Disk cleanup (Runners) or `./run.sh cleanup`; `./run.sh cron install` does it daily.",
					humanBytes(int64(h.DiskFree)), humanBytes(int64(h.DiskTotal))),
			}
		}
	}

	if h := ov.Host; cfg.MemPercent > 0 && h.MemTotal > 0 && h.MemAvail <= h.MemTotal {
		used := 100 * float64(h.MemTotal-h.MemAvail) / float64(h.MemTotal)
		thr := float64(cfg.MemPercent)
		if used >= thr || (al.isFired("memory:high") && used >= thr-5) {
			c["memory:high"] = Cond{
				Title: fmt.Sprintf("Server memory is %.0f%% used", used),
				Text: fmt.Sprintf("%s free of %s. Jobs share the RAM; if it runs out the biggest job is killed. See which runner uses it in Runners; ./run.sh swap 8G adds a cushion.",
					humanBytes(int64(h.MemAvail)), humanBytes(int64(h.MemTotal))),
				For: cfg.MemFor, // short peaks of a build are normal
			}
		}
	}

	for k, v := range al.failConditions(now) {
		c[k] = v
	}
	return c
}

// failConditions finds jobs whose last FailStreak runs all failed.
func (al *Alerts) failConditions(now time.Time) map[string]Cond {
	out := map[string]Cond{}
	n := al.cfg.FailStreak
	if n <= 0 {
		return out
	}
	rows, err := al.app.db.Query(`SELECT repo, COALESCE(workflow,''), COALESCE(job,''), conclusion, completed_at, COALESCE(url,'')
		FROM jobs WHERE self_hosted = 1 AND conclusion IN ('success','failure','timed_out') AND completed_at >= ?
		ORDER BY repo, workflow, job, completed_at DESC`, now.AddDate(0, 0, -30).Unix())
	if err != nil {
		return out
	}
	defer rows.Close()
	type grp struct {
		fails  int
		done   bool // a success ended the streak
		newest int64
		url    string
		title  string
	}
	groups := map[string]*grp{}
	for rows.Next() {
		var repo, wf, job, concl, url string
		var at int64
		if rows.Scan(&repo, &wf, &job, &concl, &at, &url) != nil {
			continue
		}
		key := repo + "/" + wf + "/" + job
		g := groups[key]
		if g == nil {
			g = &grp{title: fmt.Sprintf("%s: %s / %s", repo, wf, job)}
			groups[key] = g
		}
		if g.done {
			continue
		}
		if concl == "success" {
			g.done = true
			continue
		}
		g.fails++
		if g.fails == 1 {
			g.newest, g.url = at, url
		}
	}
	for key, g := range groups {
		if g.fails >= n && now.Sub(time.Unix(g.newest, 0)) <= al.cfg.FailWindow {
			out["fail:"+key] = Cond{
				Title: fmt.Sprintf("%s failed %d times in a row", g.title, g.fails),
				Text:  "Latest run: " + g.url,
			}
		}
	}
	return out
}

// checkOOM reports containers whose memory limit killed a process since the last check.
// Docker raises an "oom" event for the container whose cgroup hit its limit, which also
// covers a build killed inside a Docker-in-Docker daemon.
func (al *Alerts) checkOOM(ctx context.Context) {
	now := al.now()
	since := now
	if v, ok := parseUnix(kvGet(al.app.db, "alerts:oom:since")); ok {
		since = v
	}
	if min := now.Add(-time.Hour); since.Before(min) {
		since = min
	}
	evs, err := al.app.docker.Events(ctx, since, now, "oom")
	if err != nil {
		return // Docker unreachable: try the same window again next time
	}
	for _, ev := range evs {
		if ev.TimeNano <= al.lastOOM {
			continue
		}
		al.lastOOM = ev.TimeNano
		svc := ev.Actor.Attributes["com.docker.compose.service"]
		if svc == "" {
			svc = ev.Actor.Attributes["name"]
		}
		limit := ""
		if in, err := al.app.docker.Inspect(ctx, ev.Actor.ID); err == nil && in.HostConfig.Memory > 0 {
			limit = " (limit " + humanBytes(in.HostConfig.Memory) + ")"
		}
		al.Event(ctx, "oom:"+svc, "Out of memory in "+svc,
			"A process in "+svc+limit+" was killed for lack of memory, so a job probably failed. "+
				"Raise DIND_MEMORY / RUNNER_MEMORY, lower MEMORY_SLOTS, or run fewer runners (see the README, Scaling).",
			10*time.Minute)
	}
	kvSet(al.app.db, "alerts:oom:since", fmt.Sprint(now.Unix()))
}

func parseUnix(s string) (time.Time, bool) {
	var n int64
	if _, err := fmt.Sscan(s, &n); err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

// tick runs all checks once.
func (al *Alerts) tick(ctx context.Context) {
	ov := al.app.overview(ctx)
	if ov.DockerError != "" {
		// Without Docker the runner states are unknown. Report that, and keep the other
		// problems as they are rather than calling them resolved.
		conds := al.keepAll()
		conds["docker:down"] = Cond{
			Title: "Docker is not reachable from the dashboard",
			Text:  ov.DockerError + ". The runners may be down too.",
			For:   al.cfg.OfflineFor,
		}
		al.Apply(ctx, conds)
		return
	}
	al.Apply(ctx, al.conditions(ov))
	al.checkOOM(ctx)
}

// keepAll returns every tracked problem as still present.
func (al *Alerts) keepAll() map[string]Cond {
	al.mu.Lock()
	defer al.mu.Unlock()
	c := map[string]Cond{}
	for k, st := range al.state {
		if k != "docker:down" {
			c[k] = Cond{Title: st.Title, Text: st.Text, For: 0}
		}
	}
	return c
}

// Loop checks every minute until ctx ends. The first check waits one interval so that a
// restart of the dashboard does not report runners that are still starting.
func (al *Alerts) Loop(ctx context.Context) {
	t := time.NewTicker(al.cfg.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			al.tick(ctx)
		}
	}
}

func (al *Alerts) hiddenUntil(key string) int64 {
	var until int64
	if _, err := fmt.Sscan(kvGet(al.app.db, hideKeyPrefix+key), &until); err != nil || until <= al.now().Unix() {
		return 0
	}
	return until
}
