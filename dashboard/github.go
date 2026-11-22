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
	hc *http.Client
}

func newGitHub() *GitHub { return &GitHub{hc: &http.Client{Timeout: 30 * time.Second}} }

func (g *GitHub) get(ctx context.Context, token, path string, q url.Values, out any) error {
	u := "https://api.github.com" + path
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

func (g *GitHub) Repos(ctx context.Context, org, token string) ([]string, error) {
	var names []string
	for page := 1; page <= 20; page++ {
		var out []struct {
			Name     string `json:"name"`
			Archived bool   `json:"archived"`
		}
		if err := g.get(ctx, token, "/orgs/"+url.PathEscape(org)+"/repos", url.Values{
			"per_page": {"100"}, "page": {fmt.Sprint(page)}, "type": {"all"}}, &out); err != nil {
			return nil, err
		}
		for _, r := range out {
			if !r.Archived {
				names = append(names, r.Name)
			}
		}
		if len(out) < 100 {
			break
		}
	}
	return names, nil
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
