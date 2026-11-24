package main

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- savings -----------------------------------------------------------------------------

func TestSavings(t *testing.T) {
	db := testDB(t)
	kvSet(db, kvRepoVisibility, `{"priv":true,"pub":false}`)
	dhaka, _ := time.LoadLocation("Asia/Dhaka")
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, dhaka)
	add := func(id int64, repo string, at time.Time, secs float64, self int) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO jobs(job_id,run_id,repo,workflow,job,runner,conclusion,self_hosted,started_at,completed_at,seconds,url)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, id, id, repo, "CI", "j", "runner-1", "success", self, at.Unix(), at.Unix()+int64(secs), secs, ""); err != nil {
			t.Fatal(err)
		}
	}
	add(1, "priv", now.Add(-time.Hour), 61, 1)                          // 2 minutes: every job is rounded up
	add(2, "priv", now.Add(-2*time.Hour), 60, 1)                        // exactly 1
	add(3, "priv", now.Add(-3*time.Hour), 1, 1)                         // 1
	add(4, "priv", time.Date(2026, 10, 31, 23, 0, 0, 0, dhaka), 300, 1) // last month in Dhaka
	add(5, "priv", time.Date(2026, 11, 1, 0, 30, 0, 0, dhaka), 120, 1)  // this month in Dhaka (still Oct 31 in UTC)
	add(6, "pub", now.Add(-time.Hour), 3600, 1)                         // public: free on GitHub-hosted runners
	add(7, "mystery", now.Add(-time.Hour), 120, 1)                      // visibility not known yet: counted as private
	add(8, "priv", now.Add(-time.Hour), 6000, 0)                        // ran on a GitHub-hosted runner: nothing saved
	add(9, "priv", now.AddDate(-2, 0, 0), 600, 1)                       // two years ago: only in the all-time total

	s, err := computeSavings(db, now, dhaka, 0.008, 122)
	if err != nil {
		t.Fatal(err)
	}
	// This month, private: 2 + 1 + 1 + 2 (job 5) + 2 (mystery) = 8 minutes.
	if s.Month.Minutes != 8 || s.Month.USD != 0.06 {
		t.Fatalf("month: %+v", s.Month)
	}
	if s.LastMonth.Minutes != 5 || s.LastMonth.USD != 0.04 {
		t.Fatalf("last month: %+v", s.LastMonth)
	}
	if s.All.Minutes != 8+5+10 || s.PublicMinutes != 60 {
		t.Fatalf("all %+v public %d", s.All, s.PublicMinutes)
	}
	if len(s.ByMonth) != 12 || s.ByMonth[11].Label != "2026-11" || s.ByMonth[11].Minutes != 8 || s.ByMonth[10].Minutes != 5 {
		t.Fatalf("by month: %+v", s.ByMonth)
	}
	if s.USDToBDT != 122 || s.RateUSD != 0.008 {
		t.Fatalf("rates: %+v", s)
	}
	by := map[string]repoSaving{}
	for _, r := range s.ByRepo {
		by[r.Repo] = r
	}
	if r := by["priv"]; !r.Private || !r.Known || r.Month.Minutes != 6 || r.All.Minutes != 6+5+10 {
		t.Fatalf("priv: %+v", r)
	}
	if r := by["pub"]; r.Private || !r.Known || r.All.Minutes != 0 {
		t.Fatalf("pub earns nothing: %+v", r)
	}
	if r := by["mystery"]; !r.Private || r.Known || r.Month.Minutes != 2 {
		t.Fatalf("mystery: %+v", r)
	}
	if s.ByRepo[0].Repo != "priv" {
		t.Fatalf("sorted by minutes: %+v", s.ByRepo)
	}
}

// ---- backups -----------------------------------------------------------------------------

func gunzipTo(t *testing.T, data []byte) string {
	t.Helper()
	zr, err := gzip.NewReader(strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func count(t *testing.T, path, table string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	return n
}

// telegramStub records uploaded documents.
type telegramStub struct {
	mu   sync.Mutex
	docs map[string][]byte
	capt []string
	code int
	srv  *httptest.Server
}

func newTelegramStub(t *testing.T) *telegramStub {
	ts := &telegramStub{docs: map[string][]byte{}, code: 200}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		if ts.code != 200 {
			w.WriteHeader(ts.code)
			_, _ = io.WriteString(w, `{"ok":false,"description":"Bad Request: chat not found"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/sendDocument") {
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			mr := multipart.NewReader(r.Body, params["boundary"])
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				b, _ := io.ReadAll(p)
				if p.FormName() == "document" {
					ts.docs[p.FileName()] = b
				} else if p.FormName() == "caption" {
					ts.capt = append(ts.capt, string(b))
				}
			}
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

func backupApp(t *testing.T, tg *telegramStub) *App {
	t.Helper()
	cfg := Config{DockerSock: "/nonexistent", Project: "gh-runners", RunnersDir: t.TempDir(), DataDir: t.TempDir(),
		SessionTTL: time.Hour, SyncEvery: time.Hour, BackupAt: "03:30", BackupKeep: 7}
	if tg != nil {
		cfg.Alerts = AlertConfig{TelegramToken: "1:T", TelegramChat: "-5", TelegramAPI: tg.srv.URL}
	}
	app := newApp(cfg, testDB(t))
	app.loc = time.UTC
	app.alerts.n.retryDelay = time.Millisecond
	return app
}

func TestBackupRun(t *testing.T) {
	tg := newTelegramStub(t)
	app := backupApp(t, tg)
	if err := setPassword(app.db, "admin", "super-secret"); err != nil {
		t.Fatal(err)
	}
	_, _ = app.db.Exec(`INSERT INTO sessions(token_hash,user_id,created_at,expires_at) VALUES('h',1,1,9999999999)`)
	_, _ = app.db.Exec(`INSERT INTO jobs(job_id,run_id,repo,workflow,job,runner,conclusion,self_hosted,started_at,completed_at,seconds,url)
		VALUES(1,1,'web','CI','Unit','runner-1','success',1,100,160,60,'')`)
	writeAudit(app.db, "admin", "login", "1.2.3.4", "ok")

	now := time.Date(2026, 11, 24, 3, 30, 0, 0, time.UTC)
	info, err := app.backups.Run(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != "dashboard-20261124-033000.db.gz" || info.Telegram != "sent" || info.Size == 0 {
		t.Fatalf("info: %+v", info)
	}

	// The copy on the server is complete, including the users.
	raw, err := os.ReadFile(filepath.Join(app.backups.dir(), info.Name))
	if err != nil {
		t.Fatal(err)
	}
	full := gunzipTo(t, raw)
	if count(t, full, "users") != 1 || count(t, full, "sessions") != 1 || count(t, full, "jobs") != 1 || count(t, full, "audit") != 1 {
		t.Fatal("the local backup is missing data")
	}
	if fi, _ := os.Stat(filepath.Join(app.backups.dir(), info.Name)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup permissions: %v", fi.Mode())
	}

	// The copy sent to Telegram keeps the history but has no password hashes or sessions.
	tg.mu.Lock()
	sent := tg.docs["dashboard-20261124-033000-data.db.gz"]
	caption := strings.Join(tg.capt, "")
	tg.mu.Unlock()
	if len(sent) == 0 {
		t.Fatalf("nothing uploaded: %v", tg.docs)
	}
	safe := gunzipTo(t, sent)
	if count(t, safe, "users") != 0 || count(t, safe, "sessions") != 0 {
		t.Fatal("secrets were sent to Telegram")
	}
	if count(t, safe, "jobs") != 1 || count(t, safe, "audit") != 1 {
		t.Fatal("the Telegram copy lost the history")
	}
	if !strings.Contains(caption, "no passwords") {
		t.Fatalf("caption: %q", caption)
	}
	// Taking a backup does not touch the live database.
	var users int
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users)
	if users != 1 {
		t.Fatal("the live database lost its user")
	}
	// No temporary files are left behind.
	ents, _ := os.ReadDir(app.backups.dir())
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tmp") {
			t.Fatalf("leftover %s", e.Name())
		}
	}
}

func TestBackupKeepsOnlyTheLastSeven(t *testing.T) {
	app := backupApp(t, nil)
	_ = os.MkdirAll(app.backups.dir(), 0o700)
	for d := 1; d <= 9; d++ {
		_ = os.WriteFile(filepath.Join(app.backups.dir(), fmt.Sprintf("dashboard-202611%02d-033000.db.gz", d)), []byte("x"), 0o600)
	}
	_ = os.WriteFile(filepath.Join(app.backups.dir(), "notes.txt"), []byte("keep me"), 0o600)
	info, err := app.backups.Run(context.Background(), time.Date(2026, 11, 24, 3, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if info.Telegram != "not configured" {
		t.Fatalf("telegram: %q", info.Telegram)
	}
	list := app.backups.List()
	if len(list) != 7 || list[0].Name != "dashboard-20261124-033000.db.gz" || list[6].Name != "dashboard-20261104-033000.db.gz" {
		t.Fatalf("kept: %+v", list)
	}
	if _, err := os.Stat(filepath.Join(app.backups.dir(), "notes.txt")); err != nil {
		t.Fatal("deleted a file that is not a backup")
	}
}

func TestBackupTelegramFailureKeepsTheLocalCopy(t *testing.T) {
	tg := newTelegramStub(t)
	tg.code = 400
	app := backupApp(t, tg)
	info, err := app.backups.Run(context.Background(), time.Date(2026, 11, 24, 3, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("a Telegram problem must not fail the backup: %v", err)
	}
	if !strings.Contains(info.Telegram, "chat not found") || strings.Contains(info.Telegram, "1:T") {
		t.Fatalf("telegram status: %q", info.Telegram)
	}
	if len(app.backups.List()) != 1 {
		t.Fatal("local copy missing")
	}
}

func TestBackupSchedule(t *testing.T) {
	app := backupApp(t, nil)
	b := app.backups
	at := func(h, m int) time.Time { return time.Date(2026, 11, 24, h, m, 0, 0, time.UTC) }
	if b.due(at(3, 29)) {
		t.Fatal("due before BACKUP_AT")
	}
	if !b.due(at(3, 30)) || !b.due(at(15, 0)) {
		t.Fatal("not due after BACKUP_AT with no backup today")
	}
	if _, err := b.Run(context.Background(), at(3, 31)); err != nil {
		t.Fatal(err)
	}
	if b.due(at(15, 0)) {
		t.Fatal("due again the same day")
	}
	if !b.due(time.Date(2026, 11, 25, 3, 30, 0, 0, time.UTC)) {
		t.Fatal("not due the next day")
	}
	// A failed attempt is retried after an hour, not every minute.
	app2 := backupApp(t, nil)
	kvSet(app2.db, "backup:tried", fmt.Sprint(at(10, 0).Unix()))
	if app2.backups.due(at(10, 30)) || !app2.backups.due(at(11, 0)) {
		t.Fatal("retry timing")
	}
	// A manual backup made before BACKUP_AT does not replace the daily one.
	app3 := backupApp(t, nil)
	if _, err := app3.backups.Run(context.Background(), at(1, 0)); err != nil {
		t.Fatal(err)
	}
	if !app3.backups.due(at(4, 0)) {
		t.Fatal("daily backup skipped after an early manual one")
	}
	app.cfg.BackupAt = "off"
	if b.due(at(23, 0)) {
		t.Fatal("due while off")
	}
	app.cfg.BackupAt = "nonsense"
	if b.due(at(23, 0)) {
		t.Fatal("due with an invalid time")
	}
}

// ---- HTTP: alerts, backups, cancel-run ------------------------------------------------------

type opsServer struct {
	app *App
	do  func(method, path, body string, csrf bool) *http.Response
}

func newOpsServer(t *testing.T, cfg Config) *opsServer {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	cfg.RunnersDir, cfg.Project, cfg.DockerSock = t.TempDir(), "gh-runners", "/nonexistent"
	cfg.SessionTTL, cfg.SyncEvery, cfg.MaxPairs, cfg.BackupAt, cfg.BackupKeep = time.Hour, time.Hour, 5, "03:30", 7
	db := testDB(t)
	if err := setPassword(db, "admin", "super-secret"); err != nil {
		t.Fatal(err)
	}
	app := newApp(cfg, db)
	app.alerts.n.retryDelay = time.Millisecond
	srv := httptest.NewServer(app.routes())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	do := func(method, path, body string, csrf bool) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if csrf {
			req.Header.Set("X-GHR", "1")
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	return &opsServer{app: app, do: do}
}

func (o *opsServer) login(t *testing.T) {
	t.Helper()
	if r := o.do("POST", "/api/login", `{"username":"admin","password":"super-secret"}`, true); r.StatusCode != 200 {
		t.Fatalf("login: %d", r.StatusCode)
	}
}

func decode(t *testing.T, r *http.Response, v any) {
	t.Helper()
	defer r.Body.Close()
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

// githubStub plays the few GitHub endpoints "Cancel run" needs.
type githubStub struct {
	mu         sync.Mutex
	cancelled  []string
	tokens     map[string]bool
	cancelHTTP int
	runsQuery  []string
	srv        *httptest.Server
}

func newGitHubStub(t *testing.T) *githubStub {
	g := &githubStub{tokens: map[string]bool{}, cancelHTTP: 202}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orgs/acme/repos", func(w http.ResponseWriter, r *http.Request) {
		g.note(r)
		_, _ = io.WriteString(w, `[{"name":"web","private":true},{"name":"core","private":false},{"name":"old","archived":true}]`)
	})
	mux.HandleFunc("GET /repos/acme/web/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		g.note(r)
		g.mu.Lock()
		g.runsQuery = append(g.runsQuery, r.URL.RawQuery)
		g.mu.Unlock()
		_, _ = io.WriteString(w, `{"workflow_runs":[{"id":7,"name":"CI","status":"in_progress"}]}`)
	})
	mux.HandleFunc("GET /repos/acme/core/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		g.note(r)
		_, _ = io.WriteString(w, `{"workflow_runs":[]}`)
	})
	mux.HandleFunc("GET /repos/acme/web/actions/runs/7/jobs", func(w http.ResponseWriter, r *http.Request) {
		g.note(r)
		_, _ = io.WriteString(w, `{"jobs":[{"id":70,"name":"Lint","status":"completed","runner_name":"runner-2"},
			{"id":71,"name":"Build","status":"in_progress","runner_name":"runner-1","html_url":"https://github.com/acme/web/actions/runs/7/job/71"}]}`)
	})
	cancel := func(w http.ResponseWriter, r *http.Request) {
		g.note(r)
		g.mu.Lock()
		g.cancelled = append(g.cancelled, r.URL.Path)
		code := g.cancelHTTP
		g.mu.Unlock()
		w.WriteHeader(code)
		if code != 202 {
			_, _ = io.WriteString(w, `{"message":"Resource not accessible by personal access token"}`)
		} else {
			_, _ = io.WriteString(w, `{}`)
		}
	}
	mux.HandleFunc("POST /repos/acme/web/actions/runs/7/cancel", cancel)
	mux.HandleFunc("POST /repos/acme/web/actions/runs/7/force-cancel", cancel)
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func (g *githubStub) note(r *http.Request) {
	g.mu.Lock()
	g.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] = true
	g.mu.Unlock()
}

func TestCancelRun(t *testing.T) {
	gh := newGitHubStub(t)
	o := newOpsServer(t, Config{Org: "acme", CancelToken: "cancel-token", UsageToken: "usage-token", RunnerToken: "runner-token"})
	o.app.gh.base = gh.srv.URL

	if r := o.do("POST", "/api/pairs/1/cancel-run", `{}`, true); r.StatusCode != 401 {
		t.Fatalf("without login: %d", r.StatusCode)
	}
	o.login(t)
	if r := o.do("POST", "/api/pairs/1/cancel-run", `{}`, false); r.StatusCode != 403 {
		t.Fatalf("without the CSRF header: %d", r.StatusCode)
	}
	if r := o.do("POST", "/api/pairs/99/cancel-run", `{}`, true); r.StatusCode != 400 {
		t.Fatalf("unknown runner: %d", r.StatusCode)
	}

	var out struct {
		OK    bool
		Repo  string
		RunID int64
		Job   string
		Force bool
		URL   string
		Error string
	}
	decode(t, o.do("POST", "/api/pairs/1/cancel-run", `{}`, true), &out)
	if !out.OK || out.Repo != "web" || out.RunID != 7 || out.Job != "Build" || out.Force || !strings.HasSuffix(out.URL, "/job/71") {
		t.Fatalf("cancel: %+v", out)
	}
	if got := strings.Join(gh.cancelled, ","); got != "/repos/acme/web/actions/runs/7/cancel" {
		t.Fatalf("GitHub calls: %s", got)
	}
	for _, q := range gh.runsQuery {
		if !strings.Contains(q, "status=in_progress") {
			t.Fatalf("only in-progress runs should be listed: %s", q)
		}
	}
	if len(gh.tokens) != 1 || !gh.tokens["cancel-token"] {
		t.Fatalf("only the cancel token may be used: %v", gh.tokens)
	}

	out.Force = false
	decode(t, o.do("POST", "/api/pairs/1/cancel-run", `{"force":true}`, true), &out)
	if !out.OK || !out.Force || gh.cancelled[1] != "/repos/acme/web/actions/runs/7/force-cancel" {
		t.Fatalf("force cancel: %+v %v", out, gh.cancelled)
	}

	// Another runner has no job right now.
	r := o.do("POST", "/api/pairs/2/cancel-run", `{}`, true)
	decode(t, r, &out)
	if r.StatusCode != 404 || !strings.Contains(out.Error, "no job running on runner-2") {
		t.Fatalf("idle runner: %d %+v", r.StatusCode, out)
	}

	// GitHub refuses (a read-only token): the answer says what to fix.
	gh.mu.Lock()
	gh.cancelHTTP = 403
	gh.mu.Unlock()
	r = o.do("POST", "/api/pairs/1/cancel-run", `{}`, true)
	decode(t, r, &out)
	if r.StatusCode != 502 || !strings.Contains(out.Error, "Actions: Read and write on web") || !strings.Contains(out.Error, "CANCEL_TOKEN") {
		t.Fatalf("403 from GitHub: %d %+v", r.StatusCode, out)
	}
	gh.mu.Lock()
	gh.cancelHTTP = 409
	gh.mu.Unlock()
	r = o.do("POST", "/api/pairs/1/cancel-run", `{}`, true)
	decode(t, r, &out)
	if r.StatusCode != 502 || !strings.Contains(out.Error, "HTTP 409") {
		t.Fatalf("409 from GitHub: %d %+v", r.StatusCode, out)
	}

	// Every attempt is in the activity log.
	rows, _ := o.app.db.Query(`SELECT action, target, result FROM audit ORDER BY id`)
	var got []string
	for rows.Next() {
		var a, tg, res string
		_ = rows.Scan(&a, &tg, &res)
		got = append(got, a+"|"+res)
		if a != "login" && !strings.Contains(tg, "runner-") {
			t.Fatalf("audit target: %q", tg)
		}
	}
	rows.Close()
	want := []string{"login|ok", "cancel-run|ok", "force-cancel-run|ok", "cancel-run|HTTP 403 Resource not accessible by personal access token", "cancel-run|HTTP 409 Resource not accessible by personal access token"}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Fatalf("audit:\n got %v\nwant %v", got, want)
	}
}

func TestCancelRunNeedsAToken(t *testing.T) {
	o := newOpsServer(t, Config{Org: "acme"})
	o.login(t)
	var out struct{ Error string }
	r := o.do("POST", "/api/pairs/1/cancel-run", `{}`, true)
	decode(t, r, &out)
	if r.StatusCode != 409 || !strings.Contains(out.Error, "CANCEL_TOKEN") {
		t.Fatalf("%d %+v", r.StatusCode, out)
	}
}

func TestAlertsAndBackupsAPI(t *testing.T) {
	h := newHook(t)
	o := newOpsServer(t, Config{Org: "acme", Alerts: baseCfg(h.srv.URL)})
	o.login(t)

	var al struct {
		Channels []string
		Settings map[string]any
		Active   []ActiveAlert
		History  []struct{ Kind, Title, Sent string }
	}
	decode(t, o.do("GET", "/api/alerts", "", false), &al)
	if len(al.Channels) != 1 || al.Channels[0] != "webhook" || al.Settings["diskPercent"] != float64(80) || al.Settings["stuckHours"] != float64(6) || len(al.Active) != 0 {
		t.Fatalf("alerts: %+v", al)
	}

	var test struct {
		OK      bool
		Results map[string]string
	}
	decode(t, o.do("POST", "/api/alerts/test", "", true), &test)
	if !test.OK || test.Results["webhook"] != "ok" || len(h.kinds()) != 1 || !strings.HasPrefix(h.kinds()[0], "test:") {
		t.Fatalf("test alert: %+v %v", test, h.kinds())
	}
	decode(t, o.do("GET", "/api/alerts", "", false), &al)
	if len(al.History) != 1 || al.History[0].Kind != "test" || al.History[0].Sent != "webhook" {
		t.Fatalf("history: %+v", al.History)
	}

	// An active alert shows up in the overview.
	o.app.alerts.state["disk:high"] = &alertState{Key: "disk:high", Title: "Docker disk is 91% full", FiredAt: time.Now()}
	var ov struct{ Alerts []ActiveAlert }
	decode(t, o.do("GET", "/api/overview", "", false), &ov)
	if len(ov.Alerts) != 1 || ov.Alerts[0].Title != "Docker disk is 91% full" {
		t.Fatalf("overview alerts: %+v", ov.Alerts)
	}

	var bk struct {
		Enabled  bool
		At       string
		Keep     int
		Telegram bool
		List     []BackupInfo
	}
	decode(t, o.do("GET", "/api/backups", "", false), &bk)
	if !bk.Enabled || bk.At != "03:30" || bk.Keep != 7 || bk.Telegram || len(bk.List) != 0 {
		t.Fatalf("backups: %+v", bk)
	}
	if r := o.do("POST", "/api/backups", "", false); r.StatusCode != 403 {
		t.Fatalf("backup without CSRF header: %d", r.StatusCode)
	}
	var info BackupInfo
	decode(t, o.do("POST", "/api/backups", "", true), &info)
	if !strings.HasPrefix(info.Name, "dashboard-") || info.Telegram != "not configured" {
		t.Fatalf("backup now: %+v", info)
	}
	decode(t, o.do("GET", "/api/backups", "", false), &bk)
	if len(bk.List) != 1 {
		t.Fatalf("list after backup: %+v", bk)
	}
}

func TestAlertTestWithoutChannels(t *testing.T) {
	o := newOpsServer(t, Config{})
	o.login(t)
	var out struct{ Error string }
	r := o.do("POST", "/api/alerts/test", "", true)
	decode(t, r, &out)
	if r.StatusCode != 409 || !strings.Contains(out.Error, "TELEGRAM_BOT_TOKEN") {
		t.Fatalf("%d %+v", r.StatusCode, out)
	}
}

func TestUsageResponseHasSavings(t *testing.T) {
	o := newOpsServer(t, Config{HostedRate: 0.008, USDToBDT: 122})
	o.login(t)
	var out struct {
		Savings Savings
	}
	decode(t, o.do("GET", "/api/usage?days=7", "", false), &out)
	if out.Savings.RateUSD != 0.008 || out.Savings.USDToBDT != 122 || len(out.Savings.ByMonth) != 12 {
		t.Fatalf("savings in /api/usage: %+v", out.Savings)
	}
}

func TestCollectorStoresRepoVisibility(t *testing.T) {
	gh := newGitHubStub(t)
	app := newApp(Config{Org: "acme", UsageToken: "usage-token", DockerSock: "/nonexistent", RunnersDir: t.TempDir(), DataDir: t.TempDir(),
		SessionTTL: time.Hour, SyncEvery: time.Hour, BackfillDays: 1}, testDB(t))
	app.gh.base = gh.srv.URL
	// The stub has no runs endpoint for "web" with created>=; a failing repository is reported, but the
	// visibility of every repository is stored first.
	_, _ = app.collector.sync(context.Background())
	var vis map[string]bool
	if err := json.Unmarshal([]byte(kvGet(app.db, kvRepoVisibility)), &vis); err != nil {
		t.Fatal(err)
	}
	if len(vis) != 2 || !vis["web"] || vis["core"] {
		t.Fatalf("visibility (archived repositories are left out): %v", vis)
	}
}

func TestCollectorWorksWithUsageReposWhenListingFails(t *testing.T) {
	gh := newGitHubStub(t)
	gh.srv.Config.Handler = http.NotFoundHandler() // even the repository list is not allowed
	app := newApp(Config{Org: "acme", UsageToken: "usage-token", UsageRepos: []string{"web"}, DockerSock: "/nonexistent",
		RunnersDir: t.TempDir(), DataDir: t.TempDir(), SessionTTL: time.Hour, SyncEvery: time.Hour, BackfillDays: 1}, testDB(t))
	app.gh.base = gh.srv.URL
	kvSet(app.db, kvRepoVisibility, `{"web":true}`) // known from an earlier sync
	_, err := app.collector.sync(context.Background())
	if err == nil || strings.Contains(err.Error(), "list repositories") {
		t.Fatalf("with USAGE_REPOS the repository list must not be needed, got %v", err) // the per-repository 404 is expected
	}
	if got := kvGet(app.db, kvRepoVisibility); got != `{"web":true}` {
		t.Fatalf("a failed listing must not erase what is known: %q", got)
	}
}

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func readBackup(t *testing.T, app *App, name string) []byte {
	t.Helper()
	return readAll(t, filepath.Join(app.backups.dir(), name))
}

// With nothing configured and nothing recorded, the page still gets JSON arrays (it reads .length).
func TestEmptyListsAreJSONArrays(t *testing.T) {
	o := newOpsServer(t, Config{})
	o.login(t)
	for _, c := range []struct{ path, field string }{
		{"/api/alerts", "channels"}, {"/api/alerts", "active"}, {"/api/alerts", "history"},
		{"/api/backups", "list"}, {"/api/overview", "alerts"}, {"/api/audit", ""},
	} {
		r := o.do("GET", c.path, "", false)
		raw, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if c.field == "" {
			if strings.TrimSpace(string(raw)) == "null" {
				t.Errorf("%s: null instead of []", c.path)
			}
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		if got := strings.TrimSpace(string(m[c.field])); got != "[]" {
			t.Errorf("%s .%s = %s, want []", c.path, c.field, got)
		}
	}
}

func TestBackupNeverDeletesTheNewestEvenIfKeepIsZero(t *testing.T) {
	app := backupApp(t, nil)
	app.cfg.BackupKeep = 0 // a misconfiguration must not delete the backup that was just made
	if _, err := app.backups.Run(t.Context(), time.Date(2026, 11, 24, 3, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if got := app.backups.List(); len(got) != 1 {
		t.Fatalf("kept %d backups", len(got))
	}
}

func TestHideAlertBanner(t *testing.T) {
	app := backupApp(t, nil)
	al := app.alerts
	al.mu.Lock()
	al.state["disk"] = &alertState{Key: "disk", Title: "Disk", Text: "full", FiredAt: al.now()}
	al.mu.Unlock()
	if al.Hide("nope", time.Hour) {
		t.Fatal("hid an alert that does not exist")
	}
	if !al.Hide("disk", time.Hour) {
		t.Fatal("could not hide an active alert")
	}
	if got := al.Active(); len(got) != 1 || got[0].HiddenUntil == 0 {
		t.Fatalf("hidden alert must stay listed with HiddenUntil set: %+v", got)
	}
	al.mu.Lock()
	al.drop("disk") // the problem went away
	al.state["disk"] = &alertState{Key: "disk", Title: "Disk", Text: "full again", FiredAt: al.now()}
	al.mu.Unlock()
	if got := al.Active(); len(got) != 1 || got[0].HiddenUntil != 0 {
		t.Fatalf("a problem that comes back must show again: %+v", got)
	}
}
