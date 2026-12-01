package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Docker talks to the Docker Engine API over its unix socket. Only the containers of
// the runner compose project are ever listed or touched.
type Docker struct {
	hc      *http.Client
	stream  *http.Client // no timeout, for log streams
	project string
}

func newDocker(sock, project string) *Docker {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
		MaxIdleConns: 10,
	}
	return &Docker{
		hc:      &http.Client{Transport: tr, Timeout: 30 * time.Second},
		stream:  &http.Client{Transport: tr},
		project: project,
	}
}

func (d *Docker) req(ctx context.Context, c *http.Client, method, path string, q url.Values) (*http.Response, error) {
	u := "http://docker" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var e struct{ Message string }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
		return nil, fmt.Errorf("docker %s %s: %d %s", method, path, resp.StatusCode, e.Message)
	}
	return resp, nil
}

func (d *Docker) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	resp, err := d.req(ctx, d.hc, http.MethodGet, path, q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

type Container struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Created int64             `json:"Created"`
	Labels  map[string]string `json:"Labels"`
}

func (c Container) Service() string { return c.Labels["com.docker.compose.service"] }

// List returns the project's containers, running or not.
func (d *Docker) List(ctx context.Context) ([]Container, error) {
	f, _ := json.Marshal(map[string][]string{"label": {"com.docker.compose.project=" + d.project}})
	var out []Container
	err := d.getJSON(ctx, "/containers/json", url.Values{"all": {"1"}, "filters": {string(f)}}, &out)
	return out, err
}

type Inspect struct {
	State struct {
		Status     string
		Running    bool
		Restarting bool
		StartedAt  string
		FinishedAt string
		ExitCode   int
		Health     *struct{ Status string }
	}
	RestartCount int
	HostConfig   struct {
		Memory   int64
		NanoCpus int64
	}
	// Config is deliberately not decoded: its Env holds the runner token.
}

func (d *Docker) Inspect(ctx context.Context, id string) (*Inspect, error) {
	var out Inspect
	return &out, d.getJSON(ctx, "/containers/"+url.PathEscape(id)+"/json", nil, &out)
}

// Action runs start, stop or restart on a container.
func (d *Docker) Action(ctx context.Context, id, action string) error {
	q := url.Values{}
	if action == "stop" || action == "restart" {
		q.Set("t", "15")
	}
	resp, err := d.req(ctx, d.hc, http.MethodPost, "/containers/"+url.PathEscape(id)+"/"+action, q)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

type Stats struct {
	CPU      float64 `json:"cpu"`      // percent of one core x cores (docker stats style)
	MemUsed  uint64  `json:"memUsed"`  // bytes, page cache excluded
	MemLimit uint64  `json:"memLimit"` // bytes
}

func (d *Docker) Stats(ctx context.Context, id string) (Stats, error) {
	var s struct {
		CPU struct {
			Usage struct {
				Total uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
			System uint64 `json:"system_cpu_usage"`
			Online int    `json:"online_cpus"`
		} `json:"cpu_stats"`
		Pre struct {
			Usage struct {
				Total uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
			System uint64 `json:"system_cpu_usage"`
		} `json:"precpu_stats"`
		Mem struct {
			Usage uint64            `json:"usage"`
			Limit uint64            `json:"limit"`
			Stats map[string]uint64 `json:"stats"`
		} `json:"memory_stats"`
	}
	if err := d.getJSON(ctx, "/containers/"+url.PathEscape(id)+"/stats", url.Values{"stream": {"false"}}, &s); err != nil {
		return Stats{}, err
	}
	var out Stats
	if cpuD, sysD := float64(s.CPU.Usage.Total)-float64(s.Pre.Usage.Total), float64(s.CPU.System)-float64(s.Pre.System); cpuD > 0 && sysD > 0 {
		online := s.CPU.Online
		if online == 0 {
			online = 1
		}
		out.CPU = cpuD / sysD * float64(online) * 100
	}
	cache := s.Mem.Stats["inactive_file"]
	if cache == 0 {
		cache = s.Mem.Stats["total_inactive_file"]
	}
	if s.Mem.Usage > cache {
		out.MemUsed = s.Mem.Usage - cache
	}
	out.MemLimit = s.Mem.Limit
	return out, nil
}

// LogLine is one line of container output.
type LogLine struct {
	Time   time.Time `json:"t"`
	Stream string    `json:"s"` // "out" or "err"
	Text   string    `json:"m"`
}

// Logs reads the container's logs (with timestamps) and calls fn for every line until
// fn returns false, the stream ends, or ctx is cancelled.
func (d *Docker) Logs(ctx context.Context, id string, tail int, follow bool, fn func(LogLine) bool) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}, "tail": {fmt.Sprint(tail)}}
	if follow {
		q.Set("follow", "1")
	}
	c := d.hc
	if follow {
		c = d.stream
	}
	resp, err := d.req(ctx, c, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs", q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = demuxLogs(resp.Body, func(stream int, line string) bool {
		ll := LogLine{Stream: "out", Text: line}
		if stream == 2 {
			ll.Stream = "err"
		}
		if ts, rest, ok := strings.Cut(line, " "); ok {
			if t, perr := time.Parse(time.RFC3339Nano, ts); perr == nil {
				ll.Time, ll.Text = t, rest
			}
		}
		return fn(ll)
	})
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	return err
}

// demuxLogs splits Docker's multiplexed log stream (8-byte frame headers) into lines.
// Containers started with a TTY send raw text instead, which is handled as well.
func demuxLogs(r io.Reader, fn func(stream int, line string) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	first, err := br.Peek(1)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if first[0] > 2 { // not a frame header: raw TTY output
		sc := bufio.NewScanner(br)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			if !fn(1, strings.TrimRight(sc.Text(), "\r")) {
				return nil
			}
		}
		return sc.Err()
	}
	var partial [3]strings.Builder
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(br, hdr); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return err
		}
		stream := int(hdr[0])
		if stream > 2 {
			stream = 1
		}
		size := binary.BigEndian.Uint32(hdr[4:])
		buf := make([]byte, size)
		if _, err := io.ReadFull(br, buf); err != nil {
			return err
		}
		chunk := string(buf)
		for {
			i := strings.IndexByte(chunk, '\n')
			if i < 0 {
				partial[stream].WriteString(chunk)
				break
			}
			line := partial[stream].String() + chunk[:i]
			partial[stream].Reset()
			chunk = chunk[i+1:]
			if !fn(stream, strings.TrimRight(line, "\r")) {
				return nil
			}
		}
	}
	for s := range partial {
		if partial[s].Len() > 0 {
			fn(s, partial[s].String())
		}
	}
	return nil
}

var (
	reRunning  = regexp.MustCompile(`Running job: (.+?)\s*$`)
	reFinished = regexp.MustCompile(`Job (.+?) completed with result: (\w+)`)
	reListen   = regexp.MustCompile(`Listening for Jobs`)
	// Written by the job-started hook (image/job-started.sh).
	reJobInfo = regexp.MustCompile(`^ghr-job repo=([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+) run=(\d+) attempt=(\d+) server=(https://[A-Za-z0-9.:-]+) workflow=(.*)$`)
)

// JobState is what the runner's own log says it is doing.
type JobState struct {
	Current     string    `json:"current,omitempty"`
	CurrentFrom time.Time `json:"currentFrom,omitempty"`
	Repo        string    `json:"repo,omitempty"`     // repository of the current job (job-started hook)
	Workflow    string    `json:"workflow,omitempty"` // its workflow
	RunURL      string    `json:"runUrl,omitempty"`   // its run on GitHub
	Last        string    `json:"last,omitempty"`
	LastRepo    string    `json:"lastRepo,omitempty"`
	LastRunURL  string    `json:"lastRunUrl,omitempty"`
	LastResult  string    `json:"lastResult,omitempty"`
	LastAt      time.Time `json:"lastAt,omitempty"`
	Listening   bool      `json:"listening"`
}

func parseJobState(lines []LogLine) JobState {
	var st JobState
	for _, l := range lines {
		switch {
		case reRunning.MatchString(l.Text):
			st.Current = reRunning.FindStringSubmatch(l.Text)[1]
			st.CurrentFrom = l.Time
			st.Repo, st.Workflow, st.RunURL = "", "", ""
			st.Listening = false
		case reJobInfo.MatchString(l.Text):
			if st.Current == "" {
				continue // not inside a job: ignore
			}
			m := reJobInfo.FindStringSubmatch(l.Text)
			st.Repo, st.Workflow = m[1], strings.TrimSpace(m[5])
			st.RunURL = fmt.Sprintf("%s/%s/actions/runs/%s/attempts/%s", m[4], m[1], m[2], m[3])
		case reFinished.MatchString(l.Text):
			m := reFinished.FindStringSubmatch(l.Text)
			st.Last, st.LastResult, st.LastAt = m[1], m[2], l.Time
			st.LastRepo, st.LastRunURL = st.Repo, st.RunURL
			st.Current, st.CurrentFrom = "", time.Time{}
			st.Repo, st.Workflow, st.RunURL = "", "", ""
		case reListen.MatchString(l.Text):
			st.Listening = true
		}
	}
	return st
}

// DockerEvent is one entry of the Engine's event stream.
type DockerEvent struct {
	Action   string `json:"Action"`
	TimeNano int64  `json:"timeNano"`
	Actor    struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
}

// Events returns the container events of the project between two points in time. With an
// "until" in the past the Engine sends what happened and closes the stream.
func (d *Docker) Events(ctx context.Context, since, until time.Time, actions ...string) ([]DockerEvent, error) {
	filters, _ := json.Marshal(map[string][]string{
		"type":  {"container"},
		"event": actions,
		"label": {"com.docker.compose.project=" + d.project},
	})
	resp, err := d.req(ctx, d.hc, http.MethodGet, "/events", url.Values{
		"since": {fmt.Sprint(since.Unix())}, "until": {fmt.Sprint(until.Unix())}, "filters": {string(filters)},
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []DockerEvent
	dec := json.NewDecoder(resp.Body)
	for {
		var ev DockerEvent
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
		out = append(out, ev)
	}
}
