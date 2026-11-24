package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// GitHub is a minimal REST client for the few endpoints the dashboard needs.
type GitHub struct {
	hc   *http.Client
	base string // https://api.github.com; tests point it at a local server
}

func newGitHub() *GitHub {
	return &GitHub{hc: &http.Client{Timeout: 30 * time.Second}, base: "https://api.github.com"}
}

func (g *GitHub) get(ctx context.Context, token, path string, q url.Values, out any) error {
	u := g.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gh-runners-dashboard")
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct{ Message string }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
		return fmt.Errorf("GitHub %s: HTTP %d %s", path, resp.StatusCode, e.Message)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type GHRunner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	OS     string `json:"os"`
	Status string `json:"status"` // online / offline
	Busy   bool   `json:"busy"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func (g *GitHub) Runners(ctx context.Context, org, token string) ([]GHRunner, error) {
	var all []GHRunner
	for page := 1; page <= 10; page++ {
		var out struct {
			Runners []GHRunner `json:"runners"`
		}
		if err := g.get(ctx, token, "/orgs/"+url.PathEscape(org)+"/actions/runners", url.Values{
			"per_page": {"100"}, "page": {fmt.Sprint(page)}}, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runners...)
		if len(out.Runners) < 100 {
			break
		}
	}
	return all, nil
}

// GHRepo is the part of a repository the dashboard cares about.
type GHRepo struct {
	Name    string `json:"name"`
	Private bool   `json:"private"`
}

// Repos lists the organization's active (not archived) repositories with their visibility.
func (g *GitHub) Repos(ctx context.Context, org, token string) ([]GHRepo, error) {
	var repos []GHRepo
	for page := 1; page <= 20; page++ {
		var out []struct {
			GHRepo
			Archived bool `json:"archived"`
		}
		if err := g.get(ctx, token, "/orgs/"+url.PathEscape(org)+"/repos", url.Values{
			"per_page": {"100"}, "page": {fmt.Sprint(page)}, "type": {"all"}}, &out); err != nil {
			return nil, err
		}
		for _, r := range out {
			if !r.Archived {
				repos = append(repos, r.GHRepo)
			}
		}
		if len(out) < 100 {
			break
		}
	}
	return repos, nil
}

type GHRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	RunAttempt int    `json:"run_attempt"`
	UpdatedAt  string `json:"updated_at"`
}

func (g *GitHub) Runs(ctx context.Context, org, repo, token, since string) ([]GHRun, error) {
	var all []GHRun
	for page := 1; page <= 30; page++ {
		var out struct {
			Runs []GHRun `json:"workflow_runs"`
		}
		if err := g.get(ctx, token, "/repos/"+url.PathEscape(org)+"/"+url.PathEscape(repo)+"/actions/runs", url.Values{
			"per_page": {"100"}, "page": {fmt.Sprint(page)}, "created": {">=" + since}}, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runs...)
		if len(out.Runs) < 100 {
			break
		}
	}
	return all, nil
}

type GHJob struct {
	ID           int64    `json:"id"`
	RunID        int64    `json:"run_id"`
	Name         string   `json:"name"`
	WorkflowName string   `json:"workflow_name"`
	Status       string   `json:"status"`
	Conclusion   string   `json:"conclusion"`
	StartedAt    string   `json:"started_at"`
	CompletedAt  string   `json:"completed_at"`
	RunnerName   string   `json:"runner_name"`
	Labels       []string `json:"labels"`
	HTMLURL      string   `json:"html_url"`
}

func (g *GitHub) Jobs(ctx context.Context, org, repo, token string, runID int64) ([]GHJob, error) {
	var all []GHJob
	for page := 1; page <= 10; page++ {
		var out struct {
			Jobs []GHJob `json:"jobs"`
		}
		// filter=all: every attempt of a re-run job occupied a runner too.
		if err := g.get(ctx, token, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs", url.PathEscape(org), url.PathEscape(repo), runID),
			url.Values{"per_page": {"100"}, "page": {fmt.Sprint(page)}, "filter": {"all"}}, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Jobs...)
		if len(out.Jobs) < 100 {
			break
		}
	}
	return all, nil
}

// post sends an empty-bodied POST (the Actions "cancel" endpoints). It returns the HTTP
// status and GitHub's message so the caller can explain a 403 (token without write access).
func (g *GitHub) post(ctx context.Context, token, path string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.base+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gh-runners-dashboard")
	resp, err := g.hc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	var e struct{ Message string }
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
	return resp.StatusCode, e.Message, nil
}

// InProgressJob is a job that is running right now, with the run it belongs to.
type InProgressJob struct {
	Repo   string
	RunID  int64
	JobID  int64
	Name   string
	Runner string
	URL    string
}

// RunningOn finds the job a runner is working on by asking each repository for its
// in-progress runs and looking at their jobs. It is only used when someone presses
// "Cancel run", so the handful of API calls (one per repository, plus one per active run)
// is fine.
func (g *GitHub) RunningOn(ctx context.Context, org, token, runner string, repos []string) (*InProgressJob, error) {
	for _, repo := range repos {
		var runs struct {
			Runs []GHRun `json:"workflow_runs"`
		}
		if err := g.get(ctx, token, "/repos/"+url.PathEscape(org)+"/"+url.PathEscape(repo)+"/actions/runs",
			url.Values{"per_page": {"100"}, "status": {"in_progress"}}, &runs); err != nil {
			return nil, fmt.Errorf("%s: %w", repo, err)
		}
		for _, run := range runs.Runs {
			var jobs struct {
				Jobs []GHJob `json:"jobs"`
			}
			if err := g.get(ctx, token, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs", url.PathEscape(org), url.PathEscape(repo), run.ID),
				url.Values{"per_page": {"100"}, "filter": {"latest"}}, &jobs); err != nil {
				return nil, fmt.Errorf("%s: %w", repo, err)
			}
			for _, j := range jobs.Jobs {
				if j.Status == "in_progress" && j.RunnerName == runner {
					return &InProgressJob{Repo: repo, RunID: run.ID, JobID: j.ID, Name: j.Name, Runner: runner, URL: j.HTMLURL}, nil
				}
			}
		}
	}
	return nil, nil
}

// CancelRun cancels a workflow run; force skips always() steps and is for runs that
// ignore a normal cancel.
func (g *GitHub) CancelRun(ctx context.Context, org, repo, token string, runID int64, force bool) (int, string, error) {
	p := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/cancel", url.PathEscape(org), url.PathEscape(repo), runID)
	if force {
		p = fmt.Sprintf("/repos/%s/%s/actions/runs/%d/force-cancel", url.PathEscape(org), url.PathEscape(repo), runID)
	}
	return g.post(ctx, token, p)
}
