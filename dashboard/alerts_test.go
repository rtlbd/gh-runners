package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// hook is a webhook receiver that records every message it gets.
type hook struct {
	mu   sync.Mutex
	got  []map[string]any
	fail int // answer 500 this many times first
	srv  *httptest.Server
}

func newHook(t *testing.T) *hook {
	h := &hook{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.fail > 0 {
			h.fail--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		h.got = append(h.got, m)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hook) kinds() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var k []string
	for _, m := range h.got {
		k = append(k, fmt.Sprint(m["kind"])+":"+fmt.Sprint(m["title"]))
	}
	return k
}

func testAlerts(t *testing.T, cfg AlertConfig) (*Alerts, *App) {
	t.Helper()
	db := testDB(t)
	app := newApp(Config{DockerSock: "/nonexistent", Project: "gh-runners", RunnersDir: t.TempDir(), DataDir: t.TempDir(), Alerts: cfg,
		SessionTTL: time.Hour, SyncEvery: time.Hour, BackupKeep: 7, BackupAt: "03:30"}, db)
	app.alerts.n.retryDelay = time.Millisecond
	return app.alerts, app
}

func baseCfg(url string) AlertConfig {
	return AlertConfig{WebhookURL: url, Every: time.Minute, DiskPercent: 80, OfflineFor: 5 * time.Minute, StuckAfter: 6 * time.Hour,
		FailStreak: 3, FailWindow: 24 * time.Hour, Repeat: 6 * time.Hour, Resolved: true}
}

func TestAlertLifecycle(t *testing.T) {
	h := newHook(t)
	al, app := testAlerts(t, baseCfg(h.srv.URL))
	clock := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	al.now = func() time.Time { return clock }
	ctx := context.Background()
	down := map[string]Cond{"runner:3:down": {Title: "runner-3 is not running", Text: "State: stopped", For: 5 * time.Minute}}

	al.Apply(ctx, down)
	clock = clock.Add(4 * time.Minute)
	al.Apply(ctx, down)
	if len(h.kinds()) != 0 || len(al.Active()) != 0 {
		t.Fatalf("reported before it held for 5 minutes: %v", h.kinds())
	}
	clock = clock.Add(time.Minute)
	al.Apply(ctx, down)
	if got := h.kinds(); len(got) != 1 || got[0] != "alert:runner-3 is not running" {
		t.Fatalf("after 5 minutes: %v", got)
	}
	if a := al.Active(); len(a) != 1 || a[0].Key != "runner:3:down" {
		t.Fatalf("active: %+v", a)
	}
	clock = clock.Add(time.Hour)
	al.Apply(ctx, down)
	if len(h.kinds()) != 1 {
		t.Fatalf("repeated within the repeat interval: %v", h.kinds())
	}

	// A restart of the dashboard must not report the same problem again.
	al2 := newAlerts(app, baseCfg(h.srv.URL))
	al2.now = func() time.Time { return clock }
	al2.Apply(ctx, down)
	if len(h.kinds()) != 1 || len(al2.Active()) != 1 {
		t.Fatalf("restart repeated the alert: %v", h.kinds())
	}

	// Still there after the repeat interval: a reminder.
	clock = clock.Add(6 * time.Hour)
	al.Apply(ctx, down)
	if got := h.kinds(); len(got) != 2 || !strings.HasSuffix(got[1], "(still)") {
		t.Fatalf("reminder: %v", got)
	}

	// Gone for less than the grace period is not resolved; back again it is the same alert.
	clock = clock.Add(time.Minute)
	al.Apply(ctx, map[string]Cond{})
	clock = clock.Add(30 * time.Second)
	al.Apply(ctx, down)
	clock = clock.Add(time.Minute)
	al.Apply(ctx, map[string]Cond{})
	if len(h.kinds()) != 2 {
		t.Fatalf("resolved too early, or repeated: %v", h.kinds())
	}
	clock = clock.Add(2 * time.Minute)
	al.Apply(ctx, map[string]Cond{})
	if got := h.kinds(); len(got) != 3 || !strings.HasPrefix(got[2], "resolved:Resolved: runner-3") {
		t.Fatalf("resolved: %v", got)
	}
	if len(al.Active()) != 0 {
		t.Fatalf("still active after resolve: %+v", al.Active())
	}

	// A problem that disappears before it was reported leaves no trace.
	al.Apply(ctx, down)
	clock = clock.Add(time.Minute)
	al.Apply(ctx, map[string]Cond{})
	clock = clock.Add(10 * time.Minute)
	al.Apply(ctx, down)
	if len(h.kinds()) != 3 {
		t.Fatalf("a blip was reported: %v", h.kinds())
	}

	// History records what was sent.
	var n int
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM alerts WHERE sent='webhook'`).Scan(&n)
	if n != 3 {
		t.Fatalf("history rows: %d", n)
	}
}

func TestAlertResolvedCanBeSilenced(t *testing.T) {
	h := newHook(t)
	cfg := baseCfg(h.srv.URL)
	cfg.Resolved, cfg.Repeat = false, 0
	al, _ := testAlerts(t, cfg)
	clock := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	al.now = func() time.Time { return clock }
	c := map[string]Cond{"disk:high": {Title: "disk"}}
	al.Apply(context.Background(), c)
	clock = clock.Add(24 * time.Hour)
	al.Apply(context.Background(), c) // no repeat when Repeat is 0
	clock = clock.Add(time.Minute)
	al.Apply(context.Background(), map[string]Cond{})
	clock = clock.Add(3 * time.Minute)
	al.Apply(context.Background(), map[string]Cond{})
	if got := h.kinds(); len(got) != 1 || !strings.HasPrefix(got[0], "alert:") {
		t.Fatalf("got %v", got)
	}
}

func TestEventCooldown(t *testing.T) {
	h := newHook(t)
	al, _ := testAlerts(t, baseCfg(h.srv.URL))
	clock := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	al.now = func() time.Time { return clock }
	ctx := context.Background()
	al.Event(ctx, "oom:dind-1", "Out of memory in dind-1", "x", 10*time.Minute)
	clock = clock.Add(9 * time.Minute)
	al.Event(ctx, "oom:dind-1", "Out of memory in dind-1", "x", 10*time.Minute)
	al.Event(ctx, "oom:dind-2", "Out of memory in dind-2", "x", 10*time.Minute) // another container is not held back
	clock = clock.Add(2 * time.Minute)
	al.Event(ctx, "oom:dind-1", "Out of memory in dind-1", "x", 10*time.Minute)
	if got := h.kinds(); len(got) != 3 {
		t.Fatalf("events: %v", got)
	}
}

func TestConditions(t *testing.T) {
	al, app := testAlerts(t, baseCfg("http://127.0.0.1:1"))
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	al.now = func() time.Time { return now }
	pair := func(n int, state string, gh *GHRunnerView, job *JobState) PairView {
		return PairView{N: n, Name: fmt.Sprintf("runner-%d", n), Configured: true, State: state, GitHub: gh, Job: job}
	}
	online := &GHRunnerView{Status: "online"}
	ov := &Overview{Summary: Summary{Configured: 4}, Pairs: []PairView{
		pair(1, "idle", online, nil),
		pair(2, "stopped", nil, nil),
		pair(3, "idle", &GHRunnerView{Status: "offline"}, nil),
		pair(4, "busy", &GHRunnerView{Status: "online", Busy: true}, &JobState{Current: "Build", CurrentFrom: now.Add(-7*time.Hour - 12*time.Minute)}),
		{N: 5, Name: "runner-5", Configured: false, State: "absent"},
	}}
	c := al.conditions(ov)
	for _, want := range []string{"runner:2:down", "runner:3:github", "runner:4:stuck"} {
		if _, ok := c[want]; !ok {
			t.Fatalf("missing %s in %v", want, keys(c))
		}
	}
	if len(c) != 3 {
		t.Fatalf("unexpected conditions: %v", keys(c))
	}
	if c["runner:2:down"].For != 5*time.Minute || c["runner:4:stuck"].For != 0 {
		t.Fatalf("durations: %+v %+v", c["runner:2:down"], c["runner:4:stuck"])
	}
	if !strings.Contains(c["runner:4:stuck"].Title, "7h 12m") {
		t.Fatalf("stuck title: %q", c["runner:4:stuck"].Title)
	}

	// Without a GitHub token nothing is said about GitHub; a maintenance task silences runner alerts.
	ov.GitHubError = "ORG_NAME / ORG_PAT not set"
	if _, ok := al.conditions(ov)["runner:3:github"]; ok {
		t.Fatal("GitHub alert without GitHub data")
	}
	ov.GitHubError = ""
	ov.Task = &TaskView{Task: &Task{Done: false}}
	if c := al.conditions(ov); len(c) != 0 {
		t.Fatalf("runner alerts during a scale/update: %v", keys(c))
	}
	ov.Task = nil

	// Disk: reported at 80%, stays reported until it is 5 points lower.
	disk := func(used int) *Overview {
		return &Overview{Host: HostStats{DiskTotal: 100 << 30, DiskFree: uint64(100-used) << 30}}
	}
	if _, ok := al.conditions(disk(79))["disk:high"]; ok {
		t.Fatal("79% reported")
	}
	if c := al.conditions(disk(83)); c["disk:high"].Title != "Docker disk is 83% full" {
		t.Fatalf("83%%: %+v", c)
	}
	al.state["disk:high"] = &alertState{Key: "disk:high", FiredAt: now}
	if _, ok := al.conditions(disk(77))["disk:high"]; !ok {
		t.Fatal("hysteresis: 77% should still be reported while it is firing")
	}
	if _, ok := al.conditions(disk(74))["disk:high"]; ok {
		t.Fatal("74% still reported")
	}
	al.cfg.DiskPercent = 0
	if len(al.conditions(disk(99))) != 0 {
		t.Fatal("disk alert should be off with ALERT_DISK_PERCENT=0")
	}
	al.cfg.DiskPercent = 80

	// Server memory: reported at MemPercent and above, only after MemFor, with hysteresis.
	al.cfg.MemPercent, al.cfg.MemFor = 90, 5*time.Minute
	mem := func(used int) *Overview {
		return &Overview{Host: HostStats{MemTotal: 100 << 30, MemAvail: uint64(100-used) << 30}}
	}
	if _, ok := al.conditions(mem(89))["memory:high"]; ok {
		t.Fatal("89% memory reported")
	}
	if c := al.conditions(mem(93))["memory:high"]; c.Title != "Server memory is 93% used" || c.For != 5*time.Minute {
		t.Fatalf("93%% memory: %+v", c)
	}
	al.state["memory:high"] = &alertState{Key: "memory:high", FiredAt: now}
	if _, ok := al.conditions(mem(86))["memory:high"]; !ok {
		t.Fatal("memory hysteresis: 86% should still be reported while firing")
	}
	if _, ok := al.conditions(mem(84))["memory:high"]; ok {
		t.Fatal("84% memory still reported")
	}
	delete(al.state, "memory:high")
	if _, ok := al.conditions(&Overview{Host: HostStats{MemTotal: 10, MemAvail: 20}})["memory:high"]; ok {
		t.Fatal("nonsense numbers must not alert")
	}
	al.cfg.MemPercent = 0
	if _, ok := al.conditions(mem(99))["memory:high"]; ok {
		t.Fatal("memory alert should be off with ALERT_MEMORY_PERCENT=0")
	}

	// Failing jobs: the last three runs of the same job all failed.
	add := func(id int64, repo, wf, job, concl string, ago time.Duration, hosted bool) {
		self := 1
		if hosted {
			self = 0
		}
		_, err := app.db.Exec(`INSERT INTO jobs(job_id,run_id,repo,workflow,job,runner,conclusion,self_hosted,started_at,completed_at,seconds,url)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, id, id, repo, wf, job, "runner-1", concl, self,
			now.Add(-ago).Unix()-60, now.Add(-ago).Unix(), 60, fmt.Sprintf("https://example/%d", id))
		if err != nil {
			t.Fatal(err)
		}
	}
	h := time.Hour
	add(1, "core", "CI", "Unit", "failure", 5*h, false)
	add(2, "core", "CI", "Unit", "failure", 3*h, false)
	add(3, "core", "CI", "Unit", "failure", 1*h, false) // 3 in a row: reported
	add(4, "web", "CI", "Lint", "failure", 5*h, false)
	add(5, "web", "CI", "Lint", "failure", 3*h, false)
	add(6, "web", "CI", "Lint", "success", 1*h, false) // ended by a success
	add(7, "api", "CI", "Old", "failure", 90*h, false)
	add(8, "api", "CI", "Old", "failure", 80*h, false)
	add(9, "api", "CI", "Old", "failure", 72*h, false) // three days old: out of the window
	add(10, "app", "CI", "Two", "failure", 3*h, false)
	add(11, "app", "CI", "Two", "failure", 1*h, false) // only two
	add(12, "ui", "CI", "Cancelled", "failure", 5*h, false)
	add(13, "ui", "CI", "Cancelled", "cancelled", 4*h, false) // cancelled runs are ignored
	add(14, "ui", "CI", "Cancelled", "failure", 3*h, false)
	add(15, "ui", "CI", "Cancelled", "timed_out", 1*h, false) // timed out counts as a failure
	add(16, "hosted", "CI", "X", "failure", 3*h, true)
	add(17, "hosted", "CI", "X", "failure", 2*h, true)
	add(18, "hosted", "CI", "X", "failure", 1*h, true) // not our runners
	f := al.failConditions(now)
	if len(f) != 2 || f["fail:core/CI/Unit"].Title != "core: CI / Unit failed 3 times in a row" || f["fail:ui/CI/Cancelled"].Title != "ui: CI / Cancelled failed 3 times in a row" {
		t.Fatalf("failing jobs: %v", f)
	}
	if !strings.Contains(f["fail:core/CI/Unit"].Text, "https://example/3") {
		t.Fatalf("link to the latest run: %q", f["fail:core/CI/Unit"].Text)
	}
}

func keys(m map[string]Cond) []string {
	var k []string
	for key := range m {
		k = append(k, key)
	}
	return k
}

func TestNotifierChannels(t *testing.T) {
	var mu sync.Mutex
	var tgBody, dcBody map[string]any
	var tgPath string
	tgFail := 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		switch {
		case strings.HasPrefix(r.URL.Path, "/bot"):
			if tgFail > 0 {
				tgFail--
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			tgPath, tgBody = r.URL.Path, m
			_, _ = io.WriteString(w, `{"ok":true}`)
		case r.URL.Path == "/discord":
			dcBody = m
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	n := newNotifier(AlertConfig{TelegramToken: "123:SECRET", TelegramChat: "-100", TelegramAPI: srv.URL, DiscordURL: srv.URL + "/discord", Name: "home"})
	n.retryDelay = time.Millisecond
	if got := strings.Join(n.Channels(), ","); got != "telegram,discord" {
		t.Fatalf("channels: %s", got)
	}
	res := n.Send(context.Background(), Message{Kind: "alert", Title: "runner-3 is not running", Text: "State: stopped"})
	for _, r := range res {
		if r.Err != nil {
			t.Fatalf("%s: %v", r.Channel, r.Err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if tgPath != "/bot123:SECRET/sendMessage" || tgBody["chat_id"] != "-100" || tgBody["text"] != "[home] 🔴 runner-3 is not running\nState: stopped" {
		t.Fatalf("telegram: %s %v", tgPath, tgBody)
	}
	if dcBody["content"] != "[home] 🔴 runner-3 is not running\nState: stopped" {
		t.Fatalf("discord: %v", dcBody)
	}
	if am, _ := dcBody["allowed_mentions"].(map[string]any); am == nil {
		t.Fatalf("discord must not ping anyone: %v", dcBody)
	}
}

func TestNotifierErrorsDoNotLeakSecrets(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // connection refused: Go's error text contains the whole URL
	n := newNotifier(AlertConfig{TelegramToken: "123:SECRET-TOKEN", TelegramChat: "1", TelegramAPI: url, WebhookURL: url + "/hook/WEBHOOK-SECRET"})
	n.retryDelay = time.Millisecond
	for _, r := range n.Send(context.Background(), Message{Kind: "test", Title: "x"}) {
		if r.Err == nil {
			t.Fatalf("%s: expected an error", r.Channel)
		}
		if strings.Contains(r.Err.Error(), "SECRET") {
			t.Fatalf("%s: secret in error: %v", r.Channel, r.Err)
		}
	}
	if _, err := n.SendFile(context.Background(), "f.gz", []byte("x"), "c"); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("file upload error: %v", err)
	}
}

func TestNotifierRetriesAndLimits(t *testing.T) {
	h := newHook(t)
	h.fail = 2
	n := newNotifier(AlertConfig{WebhookURL: h.srv.URL})
	n.retryDelay = time.Millisecond
	if r := n.Send(context.Background(), Message{Kind: "alert", Title: "t"}); r[0].Err != nil {
		t.Fatalf("should succeed on the third try: %v", r[0].Err)
	}
	h.mu.Lock()
	h.fail = 5
	h.mu.Unlock()
	if r := n.Send(context.Background(), Message{Kind: "alert", Title: "t"}); r[0].Err == nil || !strings.Contains(r[0].Err.Error(), "HTTP 500") {
		t.Fatalf("should give up after three tries: %v", r[0].Err)
	}
	if got := clip(strings.Repeat("é", 5000), 4000); len([]rune(got)) != 4000 {
		t.Fatalf("clip counts characters: %d", len([]rune(got)))
	}
	if (&Notifier{}).telegramOn() {
		t.Fatal("telegram on without settings")
	}
	if sent, err := (&Notifier{}).SendFile(context.Background(), "f", []byte("x"), "c"); sent || err != nil {
		t.Fatalf("not configured: %v %v", sent, err)
	}
	big := newNotifier(AlertConfig{TelegramToken: "t", TelegramChat: "c", TelegramAPI: h.srv.URL})
	if _, err := big.SendFile(context.Background(), "f", make([]byte, telegramMaxFile+1), "c"); err == nil || !strings.Contains(err.Error(), "50 MB") {
		t.Fatalf("size limit: %v", err)
	}
}

func TestSendFileMultipart(t *testing.T) {
	var name, chat, caption string
	var content []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot1:T/sendDocument" {
			t.Errorf("path %s", r.URL.Path)
		}
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			switch p.FormName() {
			case "chat_id":
				chat = string(b)
			case "caption":
				caption = string(b)
			case "document":
				name, content = p.FileName(), b
			}
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	n := newNotifier(AlertConfig{TelegramToken: "1:T", TelegramChat: "-5", TelegramAPI: srv.URL})
	sent, err := n.SendFile(context.Background(), "b.db.gz", []byte("DATA"), "my caption")
	if !sent || err != nil || name != "b.db.gz" || chat != "-5" || caption != "my caption" || string(content) != "DATA" {
		t.Fatalf("sent=%v err=%v name=%q chat=%q caption=%q content=%q", sent, err, name, chat, caption, content)
	}
}

func TestCheckOOM(t *testing.T) {
	h := newHook(t)
	fd := &fakeDocker{state: map[string]string{"dind-1": "running"}}
	fd.events = []string{
		`{"Action":"oom","timeNano":1000000000,"Actor":{"ID":"id-dind-1-0123456789","Attributes":{"com.docker.compose.service":"dind-1","name":"gh-runners-dind-1-1"}}}`,
		`{"Action":"oom","timeNano":2000000000,"Actor":{"ID":"id-dind-1-0123456789","Attributes":{"com.docker.compose.service":"dind-1"}}}`,
	}
	sock := fd.serve(t)
	al, app := testAlerts(t, baseCfg(h.srv.URL))
	app.docker = newDocker(sock, "gh-runners")
	clock := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	al.now = func() time.Time { return clock }

	al.checkOOM(context.Background())
	got := h.kinds()
	if len(got) != 1 || got[0] != "event:Out of memory in dind-1" {
		t.Fatalf("two events in a row are one alert: %v", got)
	}
	h.mu.Lock()
	text := fmt.Sprint(h.got[0]["text"])
	h.mu.Unlock()
	if !strings.Contains(text, "limit 2.0 GB") || !strings.Contains(text, "MEMORY_SLOTS") {
		t.Fatalf("text: %q", text)
	}
	fd.mu.Lock()
	q := fd.eventQuery
	fd.mu.Unlock()
	if !strings.Contains(q, `"oom"`) || !strings.Contains(q, "com.docker.compose.project=gh-runners") || !strings.Contains(q, "since=") {
		t.Fatalf("events query: %s", q)
	}

	// The same events are not reported twice, even outside the cooldown.
	clock = clock.Add(time.Hour)
	al.checkOOM(context.Background())
	if len(h.kinds()) != 1 {
		t.Fatalf("old events reported again: %v", h.kinds())
	}
	if v := kvGet(app.db, "alerts:oom:since"); v != fmt.Sprint(clock.Unix()) {
		t.Fatalf("window not advanced: %q", v)
	}
}

func TestTickDockerDown(t *testing.T) {
	h := newHook(t)
	al, _ := testAlerts(t, baseCfg(h.srv.URL)) // DockerSock points nowhere
	clock := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	al.now = func() time.Time { return clock }
	// A problem that is already being reported stays when Docker cannot be asked.
	al.state["disk:high"] = &alertState{Key: "disk:high", Title: "disk", Since: clock, LastActive: clock, FiredAt: clock}
	for i := 0; i < 7; i++ {
		al.tick(context.Background())
		clock = clock.Add(time.Minute)
	}
	got := h.kinds()
	if len(got) != 1 || got[0] != "alert:Docker is not reachable from the dashboard" {
		t.Fatalf("docker outage: %v", got)
	}
	if !al.isFired("disk:high") {
		t.Fatal("an existing alert was dropped while Docker was unreachable")
	}
}
