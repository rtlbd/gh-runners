package main

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type App struct {
	cfg        Config
	db         *sql.DB
	docker     *Docker
	gh         *GitHub
	collector  *Collector
	alerts     *Alerts
	backups    *Backups
	access     *Access          // Cloudflare Access verification, nil when not configured
	challenges *challenges      // passwords that were right and wait for a two-factor code
	now        func() time.Time // the clock of the two-factor checks (tests move it)
	tasks      *Tasks
	limiter    *Limiter
	reserve    *Reserve // disk space kept back for a full disk (reserve.go)
	loc        *time.Location

	mu        sync.Mutex
	ghAt      time.Time
	ghRunners []GHRunner
	ghErr     string
	stats     map[string]cached[Stats]
	jobStates map[string]cached[JobState]
}

type cached[T any] struct {
	at  time.Time
	val T
}

func newApp(cfg Config, db *sql.DB) *App {
	loc := time.Local
	if tz := env("TZ", ""); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		} else {
			log.Printf("unknown TZ %q, using %s", tz, loc)
		}
	}
	a := &App{
		cfg: cfg, db: db, loc: loc,
		docker:    newDocker(cfg.DockerSock, cfg.Project),
		gh:        newGitHub(),
		limiter:   newLimiter(),
		tasks:     &Tasks{dir: cfg.RunnersDir, project: cfg.Project, db: db},
		stats:     map[string]cached[Stats]{},
		jobStates: map[string]cached[JobState]{},
	}
	a.collector = &Collector{app: a, kick: make(chan struct{}, 1)}
	a.challenges = newChallenges()
	if cfg.AccessTeam != "" && cfg.AccessAUD != "" {
		a.access = newAccess(cfg.AccessTeam, cfg.AccessAUD)
	}
	a.alerts = newAlerts(a, cfg.Alerts)
	a.reserve = newReserve(cfg.DataDir)
	a.backups = &Backups{app: a}
	return a
}

func (a *App) housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		_, _ = a.db.Exec(`DELETE FROM sessions WHERE expires_at < ?`, time.Now().Unix())
		_, _ = a.db.Exec(`DELETE FROM audit WHERE id NOT IN (SELECT id FROM audit ORDER BY id DESC LIMIT 5000)`)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- configuration of the runner stack ------------------------------------------------

// stackEnv reads KEY=VALUE lines from the stack's .env (written by ./run.sh and the user).
func (a *App) stackEnv() map[string]string {
	env := map[string]string{}
	f, err := os.Open(filepath.Join(a.cfg.RunnersDir, ".env"))
	if err != nil {
		return env
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			env[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return env
}

// configuredRunners reads RUNNERS from the stack's .env (what `./run.sh scale N` set).
func (a *App) configuredRunners() int {
	if x, err := strconv.Atoi(a.stackEnv()["RUNNERS"]); err == nil {
		return x
	}
	return 2
}

// MemoryConfig is what ./run.sh uses to size the per-pair memory limits (see calc_limits).
type MemoryConfig struct {
	Mode         string `json:"mode"` // "shared" (default) or "fixed"
	Slots        int    `json:"slots"`
	RunnerMemory string `json:"runnerMemory,omitempty"`
	DindMemory   string `json:"dindMemory,omitempty"`
}

func (a *App) memoryConfig() MemoryConfig {
	env := a.stackEnv()
	m := MemoryConfig{Mode: "shared", Slots: 3, RunnerMemory: env["RUNNER_MEMORY"], DindMemory: env["DIND_MEMORY"]}
	if env["MEMORY_MODE"] == "fixed" {
		m.Mode = "fixed"
	}
	if x, err := strconv.Atoi(env["MEMORY_SLOTS"]); err == nil && x > 0 {
		m.Slots = x
	}
	return m
}

var composePairRe = regexp.MustCompile(`(?m)^  runner-(\d+):`)

// maxPairs is the number of runner pairs defined in docker-compose.yml.
func (a *App) maxPairs() int {
	b, err := os.ReadFile(filepath.Join(a.cfg.RunnersDir, "docker-compose.yml"))
	if err != nil {
		return a.cfg.MaxPairs
	}
	max := 0
	for _, m := range composePairRe.FindAllStringSubmatch(string(b), -1) {
		if n, _ := strconv.Atoi(m[1]); n > max {
			max = n
		}
	}
	if max == 0 {
		return a.cfg.MaxPairs
	}
	return max
}

// ---- host ---------------------------------------------------------------------------

type HostStats struct {
	CPUs      int     `json:"cpus"`
	Load1     float64 `json:"load1"`
	Load5     float64 `json:"load5"`
	Load15    float64 `json:"load15"`
	MemTotal  uint64  `json:"memTotal"`
	MemAvail  uint64  `json:"memAvail"`
	DiskTotal uint64  `json:"diskTotal"`
	DiskFree  uint64  `json:"diskFree"`
	Uptime    float64 `json:"uptime"`
}

func hostStats(fsPath string) HostStats {
	h := HostStats{CPUs: runtime.NumCPU()}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(b))
		if len(f) >= 3 {
			h.Load1, _ = strconv.ParseFloat(f[0], 64)
			h.Load5, _ = strconv.ParseFloat(f[1], 64)
			h.Load15, _ = strconv.ParseFloat(f[2], 64)
		}
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) < 2 {
				continue
			}
			kb, _ := strconv.ParseUint(fs[1], 10, 64)
			switch fs[0] {
			case "MemTotal:":
				h.MemTotal = kb * 1024
			case "MemAvailable:":
				h.MemAvail = kb * 1024
			}
		}
		f.Close()
	}
	var st syscall.Statfs_t
	if syscall.Statfs(fsPath, &st) == nil {
		h.DiskTotal = st.Blocks * uint64(st.Bsize)
		h.DiskFree = st.Bavail * uint64(st.Bsize)
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			h.Uptime, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	return h
}

// ---- GitHub runner status (cached) ----------------------------------------------------

func (a *App) githubRunners(ctx context.Context) ([]GHRunner, string) {
	a.mu.Lock()
	if time.Since(a.ghAt) < 15*time.Second {
		r, e := a.ghRunners, a.ghErr
		a.mu.Unlock()
		return r, e
	}
	a.mu.Unlock()
	if a.cfg.Org == "" || a.cfg.RunnerToken == "" {
		return nil, "ORG_NAME / ORG_PAT not set"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := a.gh.Runners(ctx, a.cfg.Org, a.cfg.RunnerToken)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	a.mu.Lock()
	a.ghAt, a.ghErr = time.Now(), msg
	if err == nil {
		a.ghRunners = r
	}
	r = a.ghRunners
	a.mu.Unlock()
	return r, msg
}

// ---- overview ---------------------------------------------------------------------------

type ContainerView struct {
	Service   string  `json:"service"`
	ID        string  `json:"id"`
	State     string  `json:"state"`
	Status    string  `json:"status"`
	Health    string  `json:"health,omitempty"`
	StartedAt string  `json:"startedAt,omitempty"`
	Restarts  int     `json:"restarts"`
	Image     string  `json:"image"`
	MemLimit  int64   `json:"memLimit,omitempty"`
	CPULimit  float64 `json:"cpuLimit,omitempty"`
	Stats     *Stats  `json:"stats,omitempty"`
}

type GHRunnerView struct {
	Status string   `json:"status"`
	Busy   bool     `json:"busy"`
	Labels []string `json:"labels"`
}

type PairView struct {
	N          int            `json:"n"`
	Name       string         `json:"name"`
	Configured bool           `json:"configured"`
	State      string         `json:"state"` // busy, idle, connecting, restarting, stopped, absent
	Runner     *ContainerView `json:"runner,omitempty"`
	Dind       *ContainerView `json:"dind,omitempty"`
	GitHub     *GHRunnerView  `json:"github,omitempty"`
	Job        *JobState      `json:"job,omitempty"`
}

type Summary struct {
	Defined    int `json:"defined"`
	Configured int `json:"configured"`
	Present    int `json:"present"`
	Running    int `json:"running"`
	Stopped    int `json:"stopped"`
	Busy       int `json:"busy"`
	Idle       int `json:"idle"`
	Online     int `json:"online"`
	Offline    int `json:"offline"`
}

type Overview struct {
	Now     time.Time       `json:"now"`
	Org     string          `json:"org"`
	Project string          `json:"project"`
	Summary Summary         `json:"summary"`
	Pairs   []PairView      `json:"pairs"`
	Others  []ContainerView `json:"others,omitempty"`
	Memory  MemoryConfig    `json:"memory"`
	Alerts  []ActiveAlert   `json:"alerts"`
	// StuckHours: a job running longer than this is flagged (0 = off).
	StuckHours float64   `json:"stuckHours"`
	Host       HostStats `json:"host"`
	Usage      struct {
		Today bucket `json:"today"`
		Month bucket `json:"month"`
		All   bucket `json:"all"`
	} `json:"usage"`
	DockerError string          `json:"dockerError,omitempty"`
	GitHubError string          `json:"githubError,omitempty"`
	Task        *TaskView       `json:"task,omitempty"`
	Collector   CollectorStatus `json:"collector"`
	Version     string          `json:"version"`
}

func (a *App) containerView(ctx context.Context, c Container, withStats bool) *ContainerView {
	v := &ContainerView{Service: c.Service(), ID: c.ID[:min(12, len(c.ID))], State: c.State, Status: c.Status, Image: c.Image}
	if in, err := a.docker.Inspect(ctx, c.ID); err == nil {
		v.StartedAt, v.Restarts = in.State.StartedAt, in.RestartCount
		if in.State.Health != nil {
			v.Health = in.State.Health.Status
		}
		v.MemLimit = in.HostConfig.Memory
		v.CPULimit = float64(in.HostConfig.NanoCpus) / 1e9
	}
	if withStats && c.State == "running" {
		if s, ok := a.containerStats(ctx, c.ID); ok {
			v.Stats = &s
		}
	}
	return v
}

func (a *App) containerStats(ctx context.Context, id string) (Stats, bool) {
	a.mu.Lock()
	if c, ok := a.stats[id]; ok && time.Since(c.at) < 5*time.Second {
		a.mu.Unlock()
		return c.val, true
	}
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s, err := a.docker.Stats(ctx, id)
	if err != nil {
		return Stats{}, false
	}
	a.mu.Lock()
	a.stats[id] = cached[Stats]{time.Now(), s}
	a.mu.Unlock()
	return s, true
}

func (a *App) jobState(ctx context.Context, id string) JobState {
	a.mu.Lock()
	if c, ok := a.jobStates[id]; ok && time.Since(c.at) < 8*time.Second {
		a.mu.Unlock()
		return c.val
	}
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var lines []LogLine
	_ = a.docker.Logs(ctx, id, 400, false, func(l LogLine) bool { lines = append(lines, l); return true })
	st := parseJobState(lines)
	a.mu.Lock()
	a.jobStates[id] = cached[JobState]{time.Now(), st}
	a.mu.Unlock()
	return st
}

func (a *App) overview(ctx context.Context) *Overview {
	ov := &Overview{Now: time.Now(), Org: a.cfg.Org, Project: a.cfg.Project, Version: version,
		Host: hostStats(a.cfg.HostFS), Collector: a.collector.Status()}
	if t := a.tasks.Current(); t != nil {
		ov.Task = t.View(200)
	}
	configured := a.configuredRunners()
	defined := a.maxPairs()
	ov.Summary.Defined, ov.Summary.Configured = defined, configured
	ov.Memory = a.memoryConfig()
	ov.StuckHours = a.cfg.Alerts.StuckAfter.Hours()

	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var (
		wg        sync.WaitGroup
		ghRunners []GHRunner
		ghErr     string
	)
	wg.Add(1)
	go func() { defer wg.Done(); ghRunners, ghErr = a.githubRunners(ctx) }()

	containers, err := a.docker.List(ctx)
	if err != nil {
		ov.DockerError = err.Error()
	}
	byService := map[string]Container{}
	for _, c := range containers {
		byService[c.Service()] = c
	}

	ov.Pairs = make([]PairView, defined)
	for i := range ov.Pairs {
		n := i + 1
		p := &ov.Pairs[i]
		p.N, p.Name, p.Configured = n, fmt.Sprintf("runner-%d", n), n <= configured
		rc, hasR := byService[p.Name]
		dc, hasD := byService[fmt.Sprintf("dind-%d", n)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if hasR {
				p.Runner = a.containerView(ctx, rc, true)
				if rc.State == "running" {
					js := a.jobState(ctx, rc.ID)
					p.Job = &js
				}
			}
			if hasD {
				p.Dind = a.containerView(ctx, dc, true)
			}
		}()
	}
	known := map[string]bool{}
	for i := 1; i <= defined; i++ {
		known[fmt.Sprintf("runner-%d", i)], known[fmt.Sprintf("dind-%d", i)] = true, true
	}
	for _, c := range containers {
		if !known[c.Service()] {
			ov.Others = append(ov.Others, *a.containerView(ctx, c, false))
		}
	}
	wg.Wait()
	ov.GitHubError = ghErr

	gh := map[string]GHRunner{}
	for _, r := range ghRunners {
		gh[r.Name] = r
	}
	s := &ov.Summary
	for i := range ov.Pairs {
		p := &ov.Pairs[i]
		if r, ok := gh[p.Name]; ok {
			v := &GHRunnerView{Status: r.Status, Busy: r.Busy}
			for _, l := range r.Labels {
				v.Labels = append(v.Labels, l.Name)
			}
			p.GitHub = v
			if r.Status == "online" {
				s.Online++
			} else {
				s.Offline++
			}
		}
		p.State = pairState(p)
		if p.Runner != nil || p.Dind != nil {
			s.Present++
		}
		switch p.State {
		case "busy":
			s.Running++
			s.Busy++
		case "idle", "connecting":
			s.Running++
			if p.State == "idle" {
				s.Idle++
			}
		case "restarting":
			s.Running++
		case "stopped":
			s.Stopped++
		}
	}
	sort.Slice(ov.Others, func(i, k int) bool { return ov.Others[i].Service < ov.Others[k].Service })

	now := time.Now().In(a.loc)
	ov.Usage.Today = quickUsage(a.db, startOfDay(now))
	ov.Usage.Month = quickUsage(a.db, startOfMonth(now))
	ov.Usage.All = quickUsage(a.db, time.Unix(0, 0))
	return ov
}

func pairState(p *PairView) string {
	switch {
	case p.Runner == nil && p.Dind == nil:
		return "absent"
	case p.Runner != nil && p.Runner.State == "restarting":
		return "restarting"
	case p.Runner == nil || p.Dind == nil || p.Runner.State != "running" || p.Dind.State != "running":
		return "stopped"
	case (p.GitHub != nil && p.GitHub.Busy) || (p.Job != nil && p.Job.Current != ""):
		return "busy"
	case p.GitHub != nil && p.GitHub.Status == "online":
		return "idle"
	case p.GitHub == nil && p.Job != nil && p.Job.Listening:
		return "idle" // no GitHub token: trust the runner's own log
	default:
		return "connecting"
	}
}
