#!/usr/bin/env python3
"""How long did the self-hosted runners work? Per job, per repository, per runner.

Reads workflow runs and their jobs from the GitHub API and adds up the time between
each job's started_at and completed_at. Needs a token that can read Actions data:

    USAGE_TOKEN   fine-grained token, resource owner = your organization,
                  repository permission "Actions: Read-only" (and Metadata: read)
    ORG_NAME      organization (already in .env)

Run it through ./run.sh usage [--days N] [--repos a,b] [--all] [--json]
"""
import argparse
import collections
import datetime as dt
import json
import math
import os
import sys
import urllib.error
import urllib.parse
import urllib.request

API = "https://api.github.com"


def fetch(path, token, params=None):
    url = API + path + ("?" + urllib.parse.urlencode(params) if params else "")
    req = urllib.request.Request(url, headers={
        "Authorization": "Bearer " + token,
        "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": "2022-11-28",
    })
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            return json.load(resp)
    except urllib.error.HTTPError as err:
        body = err.read().decode("utf-8", "replace")[:200]
        sys.exit("GitHub API error %s for %s: %s" % (err.code, path, body))


def parse_time(value):
    return dt.datetime.fromisoformat(value.replace("Z", "+00:00"))


def job_seconds(job):
    """Wall-clock seconds the job occupied a runner, or None if it never ran."""
    if not job.get("started_at") or not job.get("completed_at"):
        return None
    if job.get("conclusion") == "skipped":
        return None
    secs = (parse_time(job["completed_at"]) - parse_time(job["started_at"])).total_seconds()
    return max(secs, 0.0)


def is_self_hosted(job):
    return "self-hosted" in (job.get("labels") or [])


def list_repos(org, token, get):
    repos, page = [], 1
    while True:
        batch = get("/orgs/%s/repos" % org, token, {"per_page": 100, "page": page, "type": "all"})
        repos += [r["name"] for r in batch if not r.get("archived")]
        if len(batch) < 100:
            return repos
        page += 1


def list_runs(org, repo, since, token, get):
    runs, page = [], 1
    while True:
        data = get("/repos/%s/%s/actions/runs" % (org, repo), token, {
            "per_page": 100, "page": page, "created": ">=" + since, "status": "completed"})
        batch = data.get("workflow_runs", [])
        runs += batch
        if len(batch) < 100:
            return runs
        page += 1


def list_jobs(org, repo, run_id, token, get):
    jobs, page = [], 1
    while True:
        data = get("/repos/%s/%s/actions/runs/%s/jobs" % (org, repo, run_id), token,
                   {"per_page": 100, "page": page, "filter": "all"})  # all attempts, not only the last
        batch = data.get("jobs", [])
        jobs += batch
        if len(batch) < 100:
            return jobs
        page += 1


def collect(org, repos, since, token, include_hosted, get=fetch):
    """Returns a list of dicts: repo, workflow, job, runner, seconds."""
    rows = []
    for repo in repos:
        for run in list_runs(org, repo, since, token, get):
            for job in list_jobs(org, repo, run["id"], token, get):
                secs = job_seconds(job)
                if secs is None or (not include_hosted and not is_self_hosted(job)):
                    continue
                rows.append({
                    "repo": repo,
                    "workflow": job.get("workflow_name") or run.get("name") or "?",
                    "job": job.get("name") or "?",
                    "runner": job.get("runner_name") or ("hosted" if not is_self_hosted(job) else "?"),
                    "seconds": secs,
                })
    return rows


def minutes(seconds):
    return seconds / 60.0


def billed(seconds):
    """GitHub bills every job rounded UP to a whole minute."""
    return math.ceil(seconds / 60.0) if seconds > 0 else 0


def table(title, groups, key_label):
    print("\n== %s" % title)
    print("%9s %9s %5s %8s  %s" % ("minutes", "rounded", "jobs", "avg", key_label))
    for key, items in sorted(groups.items(), key=lambda kv: -sum(i["seconds"] for i in kv[1])):
        total = sum(i["seconds"] for i in items)
        print("%9.1f %9d %5d %7.1fm  %s" % (
            minutes(total), sum(billed(i["seconds"]) for i in items), len(items),
            minutes(total) / len(items), key))


def group(rows, keyfn):
    out = collections.defaultdict(list)
    for r in rows:
        out[keyfn(r)].append(r)
    return out


def report(rows, since):
    if not rows:
        print("No finished jobs on self-hosted runners since %s." % since)
        return
    total = sum(r["seconds"] for r in rows)
    print("Runner usage since %s" % since)
    print("Total: %.1f minutes of job time (%d minutes rounded up per job), %d jobs"
          % (minutes(total), sum(billed(r["seconds"]) for r in rows), len(rows)))
    table("per job (repo / workflow / job)", group(rows, lambda r: "%s / %s / %s" % (r["repo"], r["workflow"], r["job"])), "job")
    table("per repository", group(rows, lambda r: r["repo"]), "repository")
    table("per runner", group(rows, lambda r: r["runner"]), "runner")
    print("\nNote: several runners work in parallel, so the total can be larger than the elapsed time.")


def main(argv=None, get=fetch):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--days", type=float, default=1.0, help="look back this many days (default 1)")
    ap.add_argument("--repos", help="comma-separated repository names (default: every repository of the organization)")
    ap.add_argument("--all", action="store_true", help="also count GitHub-hosted jobs")
    ap.add_argument("--json", action="store_true", help="print the raw rows as JSON")
    args = ap.parse_args(argv)

    org = os.environ.get("ORG_NAME")
    token = os.environ.get("USAGE_TOKEN")
    if not org or not token:
        sys.exit("Set ORG_NAME and USAGE_TOKEN (see .env.example): a fine-grained token with "
                 "repository permission 'Actions: Read-only' for the organization.")

    since = (dt.datetime.now(dt.timezone.utc) - dt.timedelta(days=args.days)).strftime("%Y-%m-%dT%H:%M:%SZ")
    repos = [r.strip() for r in args.repos.split(",")] if args.repos else list_repos(org, token, get)
    rows = collect(org, repos, since, token, args.all, get)
    if args.json:
        json.dump(rows, sys.stdout, indent=2)
        print()
    else:
        report(rows, since)


if __name__ == "__main__":
    main()
