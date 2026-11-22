package main

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Tasks runs one long operation at a time (scale, cleanup, update) through the
// stack's own ./run.sh, so the dashboard and the command line behave the same.
type Tasks struct {
	dir     string
	project string
	db      *sql.DB

	mu  sync.Mutex
	seq int64
	cur *Task
}

type Task struct {
	ID      int64     `json:"id"`
	Kind    string    `json:"kind"`
	Args    []string  `json:"args"`
	User    string    `json:"user"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitempty"`
	Done    bool      `json:"done"`
	OK      bool      `json:"ok"`
	Error   string    `json:"error,omitempty"`

	mu    sync.Mutex
	lines []string
	subs  map[chan string]struct{}
}

type TaskView struct {
	*Task
	Lines []string `json:"lines"`
}

const maxTaskLines = 3000

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

var errBusy = errors.New("another operation is still running")

func (t *Tasks) Start(user, kind string, args ...string) (*Task, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cur != nil && !t.cur.isDone() {
		return nil, errBusy
	}
	if _, err := os.Stat(t.dir + "/run.sh"); err != nil {
		return nil, fmt.Errorf("run.sh not found in %s (is the gh-runners checkout mounted?)", t.dir)
	}
	t.seq++
	task := &Task{ID: t.seq, Kind: kind, Args: args, User: user, Started: time.Now(), subs: map[chan string]struct{}{}}
	t.cur = task

	cmd := exec.Command("bash", append([]string{"./run.sh"}, args...)...)
	cmd.Dir = t.dir
	cmd.Env = append(os.Environ(), "COMPOSE_PROJECT_NAME="+t.project, "TERM=dumb", "NO_COLOR=1",
		"BUILDKIT_PROGRESS=plain", "COMPOSE_PROGRESS=plain")
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		task.finish(err)
		return task, nil
	}
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			task.append(ansiRe.ReplaceAllString(sc.Text(), ""))
		}
	}()
	go func() {
		err := cmd.Wait()
		pw.Close()
		task.finish(err)
		res := "ok"
		if err != nil {
			res = err.Error()
		}
		writeAudit(t.db, user, kind, strings.Join(args, " "), res)
	}()
	return task, nil
}

func (t *Tasks) Current() *Task {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cur
}

func (t *Task) isDone() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.Done
}

func (t *Task) append(line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, line)
	if len(t.lines) > maxTaskLines {
		t.lines = t.lines[len(t.lines)-maxTaskLines:]
	}
	for ch := range t.subs {
		select {
		case ch <- line:
		default: // slow client: drop the line rather than block the task
		}
	}
}

func (t *Task) finish(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Done, t.Ended, t.OK = true, time.Now(), err == nil
	if err != nil {
		t.Error = err.Error()
	}
	for ch := range t.subs {
		close(ch)
	}
	t.subs = map[chan string]struct{}{}
}

// View returns a copy safe to encode as JSON.
func (t *Task) View(tail int) *TaskView {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := t.lines
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	return &TaskView{Task: &Task{ID: t.ID, Kind: t.Kind, Args: t.Args, User: t.User, Started: t.Started,
		Ended: t.Ended, Done: t.Done, OK: t.OK, Error: t.Error}, Lines: append([]string(nil), lines...)}
}

// Subscribe returns the lines so far and a channel for new ones (closed when the task ends).
func (t *Task) Subscribe() ([]string, chan string, func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ch := make(chan string, 256)
	past := append([]string(nil), t.lines...)
	if t.Done {
		close(ch)
		return past, ch, func() {}
	}
	t.subs[ch] = struct{}{}
	return past, ch, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if _, ok := t.subs[ch]; ok {
			delete(t.subs, ch)
			close(ch)
		}
	}
}
