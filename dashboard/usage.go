package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// kvRepoVisibility holds {"repo": isPrivate} as of the last sync.
const kvRepoVisibility = "repos:private"

// Collector copies finished GitHub Actions jobs into SQLite so that minutes can be
// counted per repository, day and month, and kept after GitHub forgets old runs.
type Collector struct {
	app  *App
	kick chan struct{}

	mu      sync.Mutex
	running bool
	lastRun time.Time
	lastErr string
	added   int
}

type CollectorStatus struct {
	Enabled bool      `json:"enabled"`
	Running bool      `json:"running"`
	LastRun time.Time `json:"lastRun,omitempty"`
	LastErr string    `json:"lastError,omitempty"`
	Added   int       `json:"added"`
	Every   string    `json:"every"`
	Reason  string    `json:"reason,omitempty"`
}

func (c *Collector) Status() CollectorStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := CollectorStatus{Enabled: c.enabled(), Running: c.running, LastRun: c.lastRun, LastErr: c.lastErr,
		Added: c.added, Every: c.app.cfg.SyncEvery.String()}
	if !st.Enabled {
		st.Reason = "set ORG_NAME and USAGE_TOKEN (Actions: read) to record minutes"
	}
	return st
}

func (c *Collector) enabled() bool { return c.app.cfg.Org != "" && c.app.cfg.UsageToken != "" }

// Kick asks for a sync now (non-blocking).
func (c *Collector) Kick() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func (c *Collector) Loop(ctx context.Context) {
	if !c.enabled() {
		return
	}
	t := time.NewTicker(c.app.cfg.SyncEvery)
	defer t.Stop()
	c.runOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.kick:
		}
		c.runOnce(ctx)
	}
}

func (c *Collector) runOnce(ctx context.Context) {
	c.mu.Lock()
	c.running = true
	c.mu.Unlock()
	added, err := c.sync(ctx)
	c.mu.Lock()
	c.running, c.lastRun, c.added = false, time.Now(), added
	c.lastErr = ""
	if err != nil {
		c.lastErr = err.Error()
		log.Printf("usage sync: %v", err)
	}
	c.mu.Unlock()
}

func (c *Collector) sync(ctx context.Context) (int, error) {
	a := c.app
	all, err := a.gh.Repos(ctx, a.cfg.Org, a.cfg.UsageToken)
	if err != nil && len(a.cfg.UsageRepos) == 0 {
		return 0, fmt.Errorf("list repositories (or set USAGE_REPOS): %w", err)
	}
	// With USAGE_REPOS set, a token that cannot list the organization's repositories still
	// works; their visibility is then unknown and counted as private in the savings estimate.
	// Visibility decides what a minute would have cost: GitHub-hosted minutes are free in public repositories.
	vis := map[string]bool{}
	var repos []string
	for _, r := range all {
		vis[r.Name] = r.Private
		if len(a.cfg.UsageRepos) == 0 {
			repos = append(repos, r.Name)
		}
	}
	if listed := err == nil; listed {
		if b, err := json.Marshal(vis); err == nil {
			kvSet(a.db, kvRepoVisibility, string(b))
		}
	}
	if len(a.cfg.UsageRepos) > 0 {
		repos = a.cfg.UsageRepos
	}
	added := 0
	var errs []string
	for _, repo := range repos {
		n, err := c.syncRepo(ctx, repo)
		added += n
		if err != nil {
			errs = append(errs, repo+": "+err.Error())
		}
	}
	if len(errs) > 0 {
		return added, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return added, nil
}

func (c *Collector) syncRepo(ctx context.Context, repo string) (int, error) {
	a := c.app
	started := time.Now().UTC()
	since := started.AddDate(0, 0, -a.cfg.BackfillDays)
	if prev, err := time.Parse(time.RFC3339, kvGet(a.db, "sync:"+repo)); err == nil {
		since = prev.Add(-3 * time.Hour) // overlap: runs created before the last sync may finish after it
	}
	runs, err := a.gh.Runs(ctx, a.cfg.Org, repo, a.cfg.UsageToken, since.Format("2006-01-02T15:04:05Z"))
	if err != nil {
		return 0, err
	}
	added := 0
	for _, run := range runs {
		var attempt int
		var updated string
		if a.db.QueryRow(`SELECT attempt, updated_at FROM runs_seen WHERE run_id=?`, run.ID).Scan(&attempt, &updated) == nil &&
			attempt == run.RunAttempt && updated == run.UpdatedAt {
			continue
		}
		jobs, err := a.gh.Jobs(ctx, a.cfg.Org, repo, a.cfg.UsageToken, run.ID)
		if err != nil {
			return added, err
		}
		for _, j := range jobs {
			if j.Status != "completed" || j.StartedAt == "" || j.CompletedAt == "" || j.Conclusion == "skipped" {
				continue
			}
			st, err1 := time.Parse(time.RFC3339, j.StartedAt)
			en, err2 := time.Parse(time.RFC3339, j.CompletedAt)
			if err1 != nil || err2 != nil || en.Before(st) {
				continue
			}
			self := 0
			for _, l := range j.Labels {
				if l == "self-hosted" {
					self = 1
				}
			}
			wf := j.WorkflowName
			if wf == "" {
				wf = run.Name
			}
			res, err := a.db.Exec(`INSERT INTO jobs(job_id,run_id,repo,workflow,job,runner,conclusion,self_hosted,started_at,completed_at,seconds,url)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(job_id) DO UPDATE SET conclusion=excluded.conclusion, completed_at=excluded.completed_at,
				  seconds=excluded.seconds, runner=excluded.runner`,
				j.ID, j.RunID, repo, wf, j.Name, j.RunnerName, j.Conclusion, self, st.Unix(), en.Unix(), en.Sub(st).Seconds(), j.HTMLURL)
			if err != nil {
				return added, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				added++
			}
		}
		if run.Status == "completed" {
			_, _ = a.db.Exec(`INSERT INTO runs_seen(run_id,attempt,updated_at) VALUES(?,?,?)
				ON CONFLICT(run_id) DO UPDATE SET attempt=excluded.attempt, updated_at=excluded.updated_at`,
				run.ID, run.RunAttempt, run.UpdatedAt)
		}
	}
	kvSet(a.db, "sync:"+repo, started.Format(time.RFC3339))
	return added, nil
}

// quickUsage sums self-hosted job time since a point in time (cheap, for the overview).
func quickUsage(db *sql.DB, since time.Time) bucket {
	var b bucket
	_ = db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(seconds),0), COALESCE(SUM(CAST((seconds+59)/60 AS INTEGER)),0),
		COALESCE(SUM(CASE WHEN conclusion <> 'success' THEN 1 ELSE 0 END),0)
		FROM jobs WHERE self_hosted = 1 AND started_at >= ?`, since.Unix()).Scan(&b.Jobs, &b.Seconds, &b.Billed, &b.Failed)
	return b
}

// ---- aggregation --------------------------------------------------------------------

type jobRow struct {
	ID         int64   `json:"id"`
	Repo       string  `json:"repo"`
	Workflow   string  `json:"workflow"`
	Job        string  `json:"job"`
	Runner     string  `json:"runner"`
	Conclusion string  `json:"conclusion"`
	SelfHosted bool    `json:"selfHosted"`
	Started    int64   `json:"started"`
	Completed  int64   `json:"completed"`
	Seconds    float64 `json:"seconds"`
	URL        string  `json:"url"`
}

type bucket struct {
	Seconds float64 `json:"seconds"`
	Billed  int     `json:"billed"` // per-job rounded-up minutes, as GitHub bills hosted runners
	Jobs    int     `json:"jobs"`
	Failed  int     `json:"failed"`
}

func (b *bucket) add(j jobRow) {
	b.Seconds += j.Seconds
	b.Billed += int(math.Ceil(j.Seconds / 60))
	b.Jobs++
	if j.Conclusion != "success" {
		b.Failed++
	}
}

type seriesPoint struct {
	Label   string             `json:"label"`
	Seconds float64            `json:"seconds"`
	Repos   map[string]float64 `json:"repos"`
}

type repoUsage struct {
	Repo  string  `json:"repo"`
	Today bucket  `json:"today"`
	Month bucket  `json:"month"`
	Range bucket  `json:"range"`
	All   bucket  `json:"all"`
	Avg   float64 `json:"avgSeconds"`
}

type groupUsage struct {
	Key string `json:"key"`
	bucket
	AvgSeconds float64 `json:"avgSeconds"`
	MaxSeconds float64 `json:"maxSeconds"`
}

type Usage struct {
	TZ        string        `json:"tz"`
	Days      int           `json:"days"`
	Today     bucket        `json:"today"`
	Yesterday bucket        `json:"yesterday"`
	Month     bucket        `json:"month"`
	LastMonth bucket        `json:"lastMonth"`
	Range     bucket        `json:"range"`
	All       bucket        `json:"all"`
	Daily     []seriesPoint `json:"daily"`
	Monthly   []seriesPoint `json:"monthly"`
	Repos     []repoUsage   `json:"repos"`
	Runners   []groupUsage  `json:"runners"`
	TopJobs   []groupUsage  `json:"topJobs"`
	Recent    []jobRow      `json:"recent"`
	FirstJob  int64         `json:"firstJob,omitempty"`
}

func scanJobs(rows *sql.Rows) ([]jobRow, error) {
	defer rows.Close()
	var out []jobRow
	for rows.Next() {
		var j jobRow
		var self int
		if err := rows.Scan(&j.ID, &j.Repo, &j.Workflow, &j.Job, &j.Runner, &j.Conclusion, &self, &j.Started, &j.Completed, &j.Seconds, &j.URL); err != nil {
			return nil, err
		}
		j.SelfHosted = self == 1
		out = append(out, j)
	}
	return out, rows.Err()
}

const jobCols = `job_id, repo, COALESCE(workflow,''), COALESCE(job,''), COALESCE(runner,''), COALESCE(conclusion,''),
	self_hosted, started_at, completed_at, seconds, COALESCE(url,'')`

func startOfDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

func startOfMonth(t time.Time) time.Time {
	y, m, _ := t.Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, t.Location())
}

// computeUsage aggregates job minutes in the given time zone. Days are calendar days in
// loc; a job counts on the day (and month) it started.
func computeUsage(db *sql.DB, now time.Time, loc *time.Location, days int, includeHosted bool) (*Usage, error) {
	now = now.In(loc)
	today := startOfDay(now)
	rangeStart := today.AddDate(0, 0, -(days - 1))
	month := startOfMonth(now)
	lastMonth := month.AddDate(0, -1, 0)
	yearStart := month.AddDate(0, -11, 0)
	from := rangeStart
	if yearStart.Before(from) {
		from = yearStart
	}
	where := ""
	if !includeHosted {
		where = " AND self_hosted = 1"
	}

	rows, err := db.Query(`SELECT `+jobCols+` FROM jobs WHERE started_at >= ?`+where+` ORDER BY started_at`, from.Unix())
	if err != nil {
		return nil, err
	}
	jobs, err := scanJobs(rows)
	if err != nil {
		return nil, err
	}

	u := &Usage{TZ: loc.String(), Days: days}
	dayIdx := map[string]int{}
	for i := 0; i < days; i++ {
		d := rangeStart.AddDate(0, 0, i)
		dayIdx[d.Format("2006-01-02")] = i
		u.Daily = append(u.Daily, seriesPoint{Label: d.Format("2006-01-02"), Repos: map[string]float64{}})
	}
	monIdx := map[string]int{}
	for i := 0; i < 12; i++ {
		m := yearStart.AddDate(0, i, 0)
		monIdx[m.Format("2006-01")] = i
		u.Monthly = append(u.Monthly, seriesPoint{Label: m.Format("2006-01"), Repos: map[string]float64{}})
	}
	repos := map[string]*repoUsage{}
	repo := func(name string) *repoUsage {
		if repos[name] == nil {
			repos[name] = &repoUsage{Repo: name}
		}
		return repos[name]
	}
	runners := map[string]*groupUsage{}
	topJobs := map[string]*groupUsage{}

	for _, j := range jobs {
		st := time.Unix(j.Started, 0).In(loc)
		r := repo(j.Repo)
		if i, ok := dayIdx[st.Format("2006-01-02")]; ok {
			u.Daily[i].Seconds += j.Seconds
			u.Daily[i].Repos[j.Repo] += j.Seconds
		}
		if i, ok := monIdx[st.Format("2006-01")]; ok {
			u.Monthly[i].Seconds += j.Seconds
			u.Monthly[i].Repos[j.Repo] += j.Seconds
		}
		if !st.Before(today) {
			u.Today.add(j)
			r.Today.add(j)
		} else if !st.Before(today.AddDate(0, 0, -1)) {
			u.Yesterday.add(j)
		}
		if !st.Before(month) {
			u.Month.add(j)
			r.Month.add(j)
		} else if !st.Before(lastMonth) {
			u.LastMonth.add(j)
		}
		if !st.Before(rangeStart) {
			u.Range.add(j)
			r.Range.add(j)
			name := j.Runner
			if name == "" {
				name = "?"
			}
			g := runners[name]
			if g == nil {
				g = &groupUsage{Key: name}
				runners[name] = g
			}
			g.add(j)
			key := j.Repo + " / " + j.Workflow + " / " + j.Job
			t := topJobs[key]
			if t == nil {
				t = &groupUsage{Key: key}
				topJobs[key] = t
			}
			t.add(j)
			t.MaxSeconds = math.Max(t.MaxSeconds, j.Seconds)
		}
	}

	// All-time totals come straight from SQL (they can be older than the loaded window).
	allRows, err := db.Query(`SELECT repo, COUNT(*), COALESCE(SUM(seconds),0), COALESCE(SUM(CAST((seconds+59)/60 AS INTEGER)),0),
		COALESCE(SUM(CASE WHEN conclusion <> 'success' THEN 1 ELSE 0 END),0) FROM jobs WHERE 1=1` + where + ` GROUP BY repo`)
	if err != nil {
		return nil, err
	}
	for allRows.Next() {
		var name string
		var b bucket
		if err := allRows.Scan(&name, &b.Jobs, &b.Seconds, &b.Billed, &b.Failed); err != nil {
			allRows.Close()
			return nil, err
		}
		r := repo(name)
		r.All = b
		u.All.Jobs += b.Jobs
		u.All.Seconds += b.Seconds
		u.All.Billed += b.Billed
		u.All.Failed += b.Failed
	}
	allRows.Close()
	_ = db.QueryRow(`SELECT COALESCE(MIN(started_at),0) FROM jobs WHERE 1=1` + where).Scan(&u.FirstJob)

	for _, r := range repos {
		if r.All.Jobs > 0 {
			r.Avg = r.All.Seconds / float64(r.All.Jobs)
		}
		u.Repos = append(u.Repos, *r)
	}
	sort.Slice(u.Repos, func(i, k int) bool { return u.Repos[i].All.Seconds > u.Repos[k].All.Seconds })
	finish := func(m map[string]*groupUsage, limit int) []groupUsage {
		out := make([]groupUsage, 0, len(m))
		for _, g := range m {
			if g.Jobs > 0 {
				g.AvgSeconds = g.Seconds / float64(g.Jobs)
			}
			out = append(out, *g)
		}
		sort.Slice(out, func(i, k int) bool { return out[i].Seconds > out[k].Seconds })
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
		return out
	}
	u.Runners = finish(runners, 0)
	u.TopJobs = finish(topJobs, 25)

	recent, err := db.Query(`SELECT ` + jobCols + ` FROM jobs WHERE 1=1` + where + ` ORDER BY completed_at DESC LIMIT 60`)
	if err != nil {
		return nil, err
	}
	if u.Recent, err = scanJobs(recent); err != nil {
		return nil, err
	}
	return u, nil
}
