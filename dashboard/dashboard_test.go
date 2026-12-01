package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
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

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := openDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestPasswords(t *testing.T) {
	db := testDB(t)
	if err := setPassword(db, "admin", "short"); err == nil {
		t.Fatal("short password accepted")
	}
	if err := setPassword(db, "bad name", "longenough"); err == nil {
		t.Fatal("invalid username accepted")
	}
	if err := setPassword(db, "admin", "correct horse"); err != nil {
		t.Fatal(err)
	}
	if _, ok := checkPassword(db, "admin", "correct horse"); !ok {
		t.Fatal("right password rejected")
	}
	if _, ok := checkPassword(db, "admin", "wrong horse"); ok {
		t.Fatal("wrong password accepted")
	}
	if _, ok := checkPassword(db, "nobody", "correct horse"); ok {
		t.Fatal("unknown user accepted")
	}
	// Changing the password replaces the old one.
	if err := setPassword(db, "admin", "battery staple"); err != nil {
		t.Fatal(err)
	}
	if _, ok := checkPassword(db, "admin", "correct horse"); ok {
		t.Fatal("old password still works")
	}
}

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func TestDemuxLogs(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(frame(1, "first line\nsecond "))
	buf.Write(frame(2, "an error\n"))
	buf.Write(frame(1, "half\nthird\n"))
	var got []string
	if err := demuxLogs(&buf, func(s int, l string) bool { got = append(got, map[int]string{1: "o", 2: "e"}[s]+":"+l); return true }); err != nil {
		t.Fatal(err)
	}
	want := "o:first line|e:an error|o:second half|o:third"
	if strings.Join(got, "|") != want {
		t.Fatalf("got %q want %q", strings.Join(got, "|"), want)
	}
	got = nil
	_ = demuxLogs(strings.NewReader("raw one\r\nraw two\n"), func(s int, l string) bool { got = append(got, l); return true })
	if strings.Join(got, "|") != "raw one|raw two" {
		t.Fatalf("raw mode: %q", got)
	}
}

func TestParseJobState(t *testing.T) {
	ts := func(m int) time.Time { return time.Date(2026, 11, 22, 10, m, 0, 0, time.UTC) }
	lines := []LogLine{
		{Time: ts(0), Text: "√ Connected to GitHub"},
		{Time: ts(1), Text: "2026-11-22 10:01:00Z: Listening for Jobs"},
		{Time: ts(2), Text: "2026-11-22 10:02:00Z: Running job: Unit Tests"},
		{Time: ts(7), Text: "2026-11-22 10:07:00Z: Job Unit Tests completed with result: Succeeded"},
		{Time: ts(8), Text: "2026-11-22 10:08:00Z: Running job: Lint & Validate Configs"},
	}
	st := parseJobState(lines)
	if st.Current != "Lint & Validate Configs" || !st.CurrentFrom.Equal(ts(8)) {
		t.Fatalf("current: %+v", st)
	}
	if st.Last != "Unit Tests" || st.LastResult != "Succeeded" {
		t.Fatalf("last: %+v", st)
	}
	st = parseJobState(lines[:4])
	if st.Current != "" || st.Last != "Unit Tests" {
		t.Fatalf("finished: %+v", st)
	}
}

func insertJob(t *testing.T, db *sql.DB, id int64, repo, job, runner, concl string, self int, start time.Time, secs float64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO jobs(job_id,run_id,repo,workflow,job,runner,conclusion,self_hosted,started_at,completed_at,seconds,url)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, id, id, repo, "CI", job, runner, concl, self, start.Unix(), start.Unix()+int64(secs), secs, "")
	if err != nil {
		t.Fatal(err)
	}
}

func TestComputeUsage(t *testing.T) {
	db := testDB(t)
	dhaka, _ := time.LoadLocation("Asia/Dhaka") // UTC+6
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, dhaka)
	// 19:30 UTC on the 21st is 01:30 on the 22nd in Dhaka: it must count as "today".
	insertJob(t, db, 1, "web", "Unit Tests", "runner-1", "success", 1, time.Date(2026, 11, 21, 19, 30, 0, 0, time.UTC), 300)
	insertJob(t, db, 2, "web", "Lint", "runner-2", "failure", 1, now.Add(-time.Hour), 61)
	insertJob(t, db, 3, "core", "Integration", "runner-3", "success", 1, now.AddDate(0, 0, -1), 540)  // yesterday
	insertJob(t, db, 4, "core", "Build", "runner-1", "success", 1, now.AddDate(0, -1, 0), 120)        // last month
	insertJob(t, db, 5, "web", "arm64", "GitHub Actions 2", "success", 0, now.Add(-2*time.Hour), 600) // hosted
	insertJob(t, db, 6, "old", "Ancient", "runner-1", "success", 1, now.AddDate(-2, 0, 0), 60)        // outside every window

	u, err := computeUsage(db, now, dhaka, 30, false)
	if err != nil {
		t.Fatal(err)
	}
	if u.Today.Jobs != 2 || u.Today.Seconds != 361 || u.Today.Failed != 1 {
		t.Fatalf("today: %+v", u.Today)
	}
	if u.Today.Billed != 5+2 { // ceil(300/60)=5, ceil(61/60)=2
		t.Fatalf("billed: %d", u.Today.Billed)
	}
	if u.Yesterday.Seconds != 540 || u.Month.Jobs != 3 || u.LastMonth.Seconds != 120 {
		t.Fatalf("yesterday/month/last month: %+v %+v %+v", u.Yesterday, u.Month, u.LastMonth)
	}
	if u.All.Jobs != 5 || u.All.Seconds != 300+61+540+120+60 {
		t.Fatalf("all: %+v", u.All)
	}
	if last := u.Daily[len(u.Daily)-1]; last.Label != "2026-11-22" || last.Repos["web"] != 361 {
		t.Fatalf("daily today: %+v", last)
	}
	if u.Repos[0].Repo != "core" || u.Repos[0].All.Seconds != 660 {
		t.Fatalf("repos sorted by all-time: %+v", u.Repos)
	}
	withHosted, _ := computeUsage(db, now, dhaka, 30, true)
	if withHosted.Today.Jobs != 3 {
		t.Fatalf("hosted not included: %+v", withHosted.Today)
	}
	if q := quickUsage(db, startOfDay(now)); q.Seconds != 361 {
		t.Fatalf("quick usage: %+v", q)
	}
}

// fakeDocker serves the handful of Docker Engine endpoints the dashboard uses.
type fakeDocker struct {
	mu         sync.Mutex
	state      map[string]string
	actions    []string
	events     []string // JSON lines served by /events
	eventQuery string   // the filters and "since" of the last /events request
}

func (f *fakeDocker) serve(t *testing.T) string {
	sock := filepath.Join(t.TempDir(), "docker.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip("unix sockets unavailable:", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var out []Container
		for _, svc := range []string{"runner-1", "dind-1", "runner-2", "dind-2", "registry-mirror"} {
			out = append(out, Container{ID: "id-" + svc + "-0123456789", State: f.state[svc], Image: "img",
				Labels: map[string]string{"com.docker.compose.service": svc, "com.docker.compose.project": "gh-runners"}})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"State":{"Status":"running","StartedAt":"2026-11-22T00:00:00Z","Health":{"Status":"healthy"}},"RestartCount":1,"HostConfig":{"Memory":2147483648,"NanoCpus":4000000000}}`)
	})
	mux.HandleFunc("GET /containers/{id}/stats", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"cpu_stats":{"cpu_usage":{"total_usage":2000},"system_cpu_usage":20000,"online_cpus":4},
			"precpu_stats":{"cpu_usage":{"total_usage":1000},"system_cpu_usage":10000},
			"memory_stats":{"usage":600,"limit":2000,"stats":{"inactive_file":100}}}`)
	})
	mux.HandleFunc("GET /containers/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(frame(1, "2026-11-22T10:00:00Z Listening for Jobs\n"))
		_, _ = w.Write(frame(1, "2026-11-22T10:01:00Z 2026-11-22 10:01:00Z: Running job: Build\n"))
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		q := r.URL.Query()
		f.eventQuery = q.Get("filters") + " since=" + q.Get("since") + " until=" + q.Get("until")
		for _, line := range f.events {
			_, _ = io.WriteString(w, line+"\n")
		}
	})
	mux.HandleFunc("POST /containers/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.actions = append(f.actions, r.PathValue("action")+":"+r.PathValue("id"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func TestHTTPFlow(t *testing.T) {
	fd := &fakeDocker{state: map[string]string{"runner-1": "running", "dind-1": "running", "runner-2": "exited", "dind-2": "exited"}}
	sock := fd.serve(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".env"), []byte("ORG_NAME=acme\nRUNNERS=2\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services:\n  runner-1:\n  runner-2:\n  runner-3:\n"), 0o600)

	db := testDB(t)
	if err := setPassword(db, "admin", "super-secret"); err != nil {
		t.Fatal(err)
	}
	app := newApp(Config{DockerSock: sock, Project: "gh-runners", RunnersDir: dir, HostFS: "/", SessionTTL: time.Hour, MaxPairs: 5, SyncEvery: time.Hour}, db)
	srv := httptest.NewServer(app.routes())
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}

	do := func(method, path, body string, hdr bool) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if hdr {
			req.Header.Set("X-GHR", "1")
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	if r := do("GET", "/api/overview", "", true); r.StatusCode != 401 {
		t.Fatalf("overview without login: %d", r.StatusCode)
	}
	if r := do("POST", "/api/login", `{"username":"admin","password":"nope-nope"}`, true); r.StatusCode != 401 {
		t.Fatalf("bad login: %d", r.StatusCode)
	}
	if r := do("POST", "/api/login", `{"username":"admin","password":"super-secret"}`, true); r.StatusCode != 200 {
		t.Fatalf("login: %d", r.StatusCode)
	}

	r := do("GET", "/api/overview", "", false)
	var ov Overview
	if err := json.NewDecoder(r.Body).Decode(&ov); err != nil {
		t.Fatal(err)
	}
	if ov.Summary.Defined != 3 || ov.Summary.Configured != 2 {
		t.Fatalf("defined/configured: %+v", ov.Summary)
	}
	if ov.Pairs[0].State != "busy" || ov.Pairs[0].Job == nil || ov.Pairs[0].Job.Current != "Build" {
		t.Fatalf("runner-1 should be busy with Build: %+v", ov.Pairs[0])
	}
	if ov.Pairs[0].Runner.Stats == nil || ov.Pairs[0].Runner.Stats.MemUsed != 500 || ov.Pairs[0].Runner.Stats.CPU != 40 {
		t.Fatalf("stats: %+v", ov.Pairs[0].Runner.Stats)
	}
	if ov.Pairs[1].State != "stopped" || ov.Pairs[2].State != "absent" || ov.Summary.Stopped != 1 {
		t.Fatalf("states: %s %s %+v", ov.Pairs[1].State, ov.Pairs[2].State, ov.Summary)
	}

	// State-changing calls need the X-GHR header (CSRF guard).
	if r := do("POST", "/api/pairs/2/start", "", false); r.StatusCode != 403 {
		t.Fatalf("missing X-GHR: %d", r.StatusCode)
	}
	if r := do("POST", "/api/pairs/2/start", "", true); r.StatusCode != 200 {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("start: %d %s", r.StatusCode, b)
	}
	if r := do("POST", "/api/pairs/1/restart", "", true); r.StatusCode != 200 {
		t.Fatalf("restart: %d", r.StatusCode)
	}
	if r := do("POST", "/api/pairs/3/start", "", true); r.StatusCode != 409 {
		t.Fatalf("absent pair: %d", r.StatusCode)
	}
	fd.mu.Lock()
	got := strings.Join(fd.actions, ",")
	fd.mu.Unlock()
	want := "start:id-dind-2-0123456789,start:id-runner-2-0123456789,restart:id-dind-1-0123456789,restart:id-runner-1-0123456789"
	if got != want {
		t.Fatalf("docker actions:\n got %s\nwant %s", got, want)
	}

	// Live logs come back as Server-Sent Events.
	r = do("GET", "/api/logs/runner-1?follow=0&tail=10", "", false)
	body, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(body), `"m":"Listening for Jobs"`) || !strings.Contains(string(body), "event: end") {
		t.Fatalf("logs stream: %s", body)
	}
	if r := do("GET", "/api/logs/../etc", "", false); r.StatusCode == 200 {
		t.Fatal("path traversal in service name accepted")
	}
	// The shared helper services have logs too; anything else is refused.
	r = do("GET", "/api/logs/registry-mirror?follow=0&tail=10", "", false)
	if body, _ := io.ReadAll(r.Body); r.StatusCode != 200 || !strings.Contains(string(body), "event: end") {
		t.Fatalf("registry-mirror logs: %d %s", r.StatusCode, body)
	}
	if r := do("GET", "/api/logs/cache-server?follow=0", "", false); r.StatusCode != http.StatusNotFound {
		t.Fatalf("cache-server is not running in the fake, want 404 got %d", r.StatusCode)
	}
	for _, bad := range []string{"dashboard-1", "proxy", "registry-mirror-2", "runner-100"} {
		if r := do("GET", "/api/logs/"+bad, "", false); r.StatusCode != http.StatusBadRequest {
			t.Fatalf("service %q should be refused with 400, got %d", bad, r.StatusCode)
		}
	}

	if r := do("GET", "/api/usage?days=7", "", false); r.StatusCode != 200 {
		t.Fatalf("usage: %d", r.StatusCode)
	}
	if r := do("POST", "/api/scale", `{"count":9}`, true); r.StatusCode != 400 {
		t.Fatalf("scale out of range: %d", r.StatusCode)
	}
	if r := do("GET", "/", "", false); r.StatusCode != 200 || !strings.Contains(r.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("index/CSP: %d %q", r.StatusCode, r.Header.Get("Content-Security-Policy"))
	}
	if r := do("POST", "/api/logout", "", true); r.StatusCode != 200 {
		t.Fatalf("logout: %d", r.StatusCode)
	}
	if r := do("GET", "/api/overview", "", false); r.StatusCode != 401 {
		t.Fatalf("after logout: %d", r.StatusCode)
	}
}

func TestLoginLockout(t *testing.T) {
	db := testDB(t)
	_ = setPassword(db, "admin", "super-secret")
	app := newApp(Config{SessionTTL: time.Hour, SyncEvery: time.Hour, DockerSock: "/nonexistent"}, db)
	h := app.routes()
	code := func(pw string) int {
		req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"admin","password":"`+pw+`"}`))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	for i := 0; i < 5; i++ {
		if c := code("wrong-pass"); c != 401 {
			t.Fatalf("attempt %d: %d", i, c)
		}
	}
	if c := code("super-secret"); c != 429 {
		t.Fatalf("expected lockout even with the right password, got %d", c)
	}
}

func TestScaleTaskStreamsRunShOutput(t *testing.T) {
	dir := t.TempDir()
	script := "#!/usr/bin/env bash\necho \"scaling to $2 in project $COMPOSE_PROJECT_NAME\"\nsleep 0.2\necho done\n"
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("  runner-1:\n  runner-2:\n  runner-3:\n"), 0o600)
	db := testDB(t)
	_ = setPassword(db, "admin", "super-secret")
	app := newApp(Config{RunnersDir: dir, Project: "gh-runners", DockerSock: "/nonexistent", SessionTTL: time.Hour, SyncEvery: time.Hour, MaxPairs: 5}, db)
	srv := httptest.NewServer(app.routes())
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	post := func(path, body string) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		req.Header.Set("X-GHR", "1")
		r, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	post("/api/login", `{"username":"admin","password":"super-secret"}`)
	if r := post("/api/scale", `{"count":3}`); r.StatusCode != 202 {
		t.Fatalf("scale: %d", r.StatusCode)
	}
	if r := post("/api/scale", `{"count":2}`); r.StatusCode != 409 {
		t.Fatalf("second operation while busy: %d", r.StatusCode)
	}
	r, err := c.Get(srv.URL + "/api/task/stream")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r.Body) // returns when the task ends
	s := string(body)
	if !strings.Contains(s, `"scaling to 3 in project gh-runners"`) || !strings.Contains(s, `"done"`) || !strings.Contains(s, `"ok":true`) {
		t.Fatalf("task stream: %s", s)
	}
}

func TestStackEnvAndMemoryConfig(t *testing.T) {
	dir := t.TempDir()
	app := &App{cfg: Config{RunnersDir: dir}}
	if got := app.memoryConfig(); got.Mode != "shared" || got.Slots != 3 || got.DindMemory != "" || app.configuredRunners() != 2 {
		t.Fatalf("defaults without .env: %+v runners=%d", got, app.configuredRunners())
	}
	env := "# comment\nORG_NAME=x\nRUNNERS=7\nMEMORY_MODE=fixed\nMEMORY_SLOTS=4\nDIND_MEMORY=\"6g\"\n  RUNNER_MEMORY = '2g'\nBROKEN LINE\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	got := app.memoryConfig()
	if got.Mode != "fixed" || got.Slots != 4 || got.DindMemory != "6g" || got.RunnerMemory != "2g" {
		t.Fatalf("memory config: %+v", got)
	}
	if n := app.configuredRunners(); n != 7 {
		t.Fatalf("RUNNERS: %d", n)
	}
	_ = os.WriteFile(filepath.Join(dir, ".env"), []byte("MEMORY_SLOTS=0\nRUNNERS=abc\n"), 0o600)
	if got := app.memoryConfig(); got.Slots != 3 || app.configuredRunners() != 2 {
		t.Fatalf("invalid values must fall back to defaults: %+v", got)
	}
}

func TestParseJobStateRepository(t *testing.T) {
	ts := func(m int) time.Time { return time.Date(2026, 12, 1, 10, m, 0, 0, time.UTC) }
	info := "ghr-job repo=acme/web-app run=4242 attempt=2 server=https://github.com workflow=CI build & test"
	lines := []LogLine{
		{Time: ts(0), Text: info}, // before any job: ignored
		{Time: ts(1), Text: "2026-12-01 10:01:00Z: Running job: Unit Tests"},
		{Time: ts(1), Text: info},
	}
	st := parseJobState(lines)
	if st.Repo != "acme/web-app" || st.Workflow != "CI build & test" ||
		st.RunURL != "https://github.com/acme/web-app/actions/runs/4242/attempts/2" {
		t.Fatalf("current job repository: %+v", st)
	}

	lines = append(lines,
		LogLine{Time: ts(5), Text: "2026-12-01 10:05:00Z: Job Unit Tests completed with result: Failed"},
		LogLine{Time: ts(6), Text: "2026-12-01 10:06:00Z: Running job: Lint"}) // the next job has not said yet
	st = parseJobState(lines)
	if st.LastRepo != "acme/web-app" || st.LastRunURL == "" || st.Repo != "" || st.RunURL != "" {
		t.Fatalf("a new job must not inherit the repository of the last one: %+v", st)
	}

	for _, bad := range []string{
		"ghr-job repo=acme/web run=1 attempt=1 server=javascript:alert(1) workflow=x", // not an https link
		"ghr-job repo=acme/web run=x attempt=1 server=https://github.com workflow=x",  // run is not a number
		"ghr-job repo=../../etc run=1 attempt=1 server=https://github.com workflow=x", // not owner/name
		"some step printed: ghr-job repo=a/b run=1 attempt=1 server=https://github.com workflow=x",
	} {
		st := parseJobState([]LogLine{{Time: ts(1), Text: "Running job: X"}, {Time: ts(2), Text: bad}})
		if st.Repo != "" || st.RunURL != "" {
			t.Fatalf("accepted %q: %+v", bad, st)
		}
	}
}
