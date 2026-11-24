package main

import (
	"database/sql"
	"encoding/json"
	"math"
	"sort"
	"time"
)

// Savings estimates what the minutes run on these runners would have cost on GitHub-hosted
// runners: every job rounded up to whole minutes (as GitHub bills) times the hosted price.
// Public repositories are free on GitHub-hosted runners, so their minutes save nothing.
// It is the list price: free minutes included in a GitHub plan are not taken off.

// Money is minutes and what they would have cost.
type Money struct {
	Minutes int     `json:"minutes"`
	USD     float64 `json:"usd"`
}

type repoSaving struct {
	Repo      string `json:"repo"`
	Private   bool   `json:"private"`
	Known     bool   `json:"known"` // visibility is known from the last sync
	Month     Money  `json:"month"`
	LastMonth Money  `json:"lastMonth"`
	All       Money  `json:"all"`
}

type monthSaving struct {
	Label string `json:"label"`
	Money
}

type Savings struct {
	RateUSD       float64       `json:"rateUsd"`
	USDToBDT      float64       `json:"usdToBdt"` // 0: dollars only
	Month         Money         `json:"month"`
	LastMonth     Money         `json:"lastMonth"`
	All           Money         `json:"all"`
	PublicMinutes int           `json:"publicMinutes"` // all time, in public repositories: free anyway
	ByRepo        []repoSaving  `json:"byRepo"`
	ByMonth       []monthSaving `json:"byMonth"` // the last 12 months, oldest first
}

func computeSavings(db *sql.DB, now time.Time, loc *time.Location, rate, usdToBDT float64) (*Savings, error) {
	now = now.In(loc)
	month := startOfMonth(now)
	lastMonth := month.AddDate(0, -1, 0)
	first := month.AddDate(0, -11, 0)

	vis := map[string]bool{} // repo -> private
	if raw := kvGet(db, kvRepoVisibility); raw != "" {
		_ = json.Unmarshal([]byte(raw), &vis)
	}

	rows, err := db.Query(`SELECT repo, started_at, seconds FROM jobs WHERE self_hosted = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	s := &Savings{RateUSD: rate, USDToBDT: usdToBDT}
	months := map[string]int{}
	for i := 0; i < 12; i++ {
		m := first.AddDate(0, i, 0)
		months[m.Format("2006-01")] = i
		s.ByMonth = append(s.ByMonth, monthSaving{Label: m.Format("2006-01")})
	}
	repos := map[string]*repoSaving{}
	for rows.Next() {
		var repo string
		var started int64
		var seconds float64
		if err := rows.Scan(&repo, &started, &seconds); err != nil {
			return nil, err
		}
		r := repos[repo]
		if r == nil {
			priv, known := vis[repo]
			r = &repoSaving{Repo: repo, Private: priv || !known, Known: known}
			repos[repo] = r
		}
		mins := int(math.Ceil(seconds / 60))
		if !r.Private {
			s.PublicMinutes += mins
			continue
		}
		st := time.Unix(started, 0).In(loc)
		r.All.Minutes += mins
		s.All.Minutes += mins
		switch {
		case !st.Before(month):
			r.Month.Minutes += mins
			s.Month.Minutes += mins
		case !st.Before(lastMonth):
			r.LastMonth.Minutes += mins
			s.LastMonth.Minutes += mins
		}
		if i, ok := months[st.Format("2006-01")]; ok {
			s.ByMonth[i].Minutes += mins
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	price := func(m *Money) { m.USD = math.Round(float64(m.Minutes)*rate*100) / 100 }
	price(&s.Month)
	price(&s.LastMonth)
	price(&s.All)
	for i := range s.ByMonth {
		price(&s.ByMonth[i].Money)
	}
	for _, r := range repos {
		price(&r.Month)
		price(&r.LastMonth)
		price(&r.All)
		s.ByRepo = append(s.ByRepo, *r)
	}
	sort.Slice(s.ByRepo, func(i, k int) bool {
		a, b := s.ByRepo[i], s.ByRepo[k]
		if a.All.Minutes != b.All.Minutes {
			return a.All.Minutes > b.All.Minutes
		}
		return a.Repo < b.Repo
	})
	return s, nil
}
