// Command dashboard is a small web dashboard for the gh-runners stack: runner state,
// live logs, start/stop/restart/scale, and how many minutes each repository used.
package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "time/tzdata" // time zones without relying on the image's zoneinfo
)

var version = "dev"

// Config is read from the environment (see .env.example).
type Config struct {
	Listen       string
	DataDir      string
	RunnersDir   string // checkout of gh-runners (run.sh, docker-compose.yml, .env)
	Project      string // docker compose project of the runners
	DockerSock   string
	HostFS       string // any path on the host's Docker filesystem, for disk usage
	Org          string
	RunnerToken  string // ORG_PAT: lists runners (Self-hosted runners: read)
	UsageToken   string // Actions: read on the repositories, for job minutes
	UsageRepos   []string
	SyncEvery    time.Duration
	BackfillDays int
	SessionTTL   time.Duration
	TrustProxy   bool
	MaxPairs     int
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if n, err := strconv.Atoi(env(key, "")); err == nil {
		return n
	}
	return def
}

func loadConfig() Config {
	c := Config{
		Listen:       env("LISTEN", ":8090"),
		DataDir:      env("DATA_DIR", "./data"),
		RunnersDir:   env("RUNNERS_DIR", ".."),
		Project:      env("RUNNERS_PROJECT", "gh-runners"),
		DockerSock:   env("DOCKER_SOCK", "/var/run/docker.sock"),
		HostFS:       env("HOSTFS", "/"),
		Org:          env("ORG_NAME", ""),
		RunnerToken:  env("ORG_PAT", ""),
		UsageToken:   env("USAGE_TOKEN", env("ORG_PAT", "")),
		SyncEvery:    time.Duration(envInt("USAGE_SYNC_MINUTES", 10)) * time.Minute,
		BackfillDays: envInt("USAGE_BACKFILL_DAYS", 30),
		SessionTTL:   time.Duration(envInt("SESSION_HOURS", 168)) * time.Hour,
		TrustProxy:   env("TRUST_PROXY", "") == "1",
		MaxPairs:     envInt("MAX_RUNNERS", 10),
	}
	for _, r := range strings.Split(env("USAGE_REPOS", ""), ",") {
		if r = strings.TrimSpace(r); r != "" {
			c.UsageRepos = append(c.UsageRepos, r)
		}
	}
	if c.SyncEvery < time.Minute {
		c.SyncEvery = time.Minute
	}
	return c
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("dashboard: ")
	cfg := loadConfig()

	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"serve"}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	db, err := openDB(cfg.DataDir)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	switch args[0] {
	case "serve":
		serve(cfg, db)
	case "user":
		if err := userCmd(db, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintln(os.Stderr, "usage: dashboard [serve | user set NAME | user count | user delete NAME | version]")
		os.Exit(2)
	}
}

// userCmd manages dashboard users from the command line. The password is read from
// stdin so it never appears in the process list or shell history.
func userCmd(db *sql.DB, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: user set NAME | user count | user delete NAME")
	}
	switch args[0] {
	case "count":
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
			return err
		}
		fmt.Println(n)
		return nil
	case "set":
		if len(args) != 2 {
			return errors.New("usage: user set NAME   (password on stdin)")
		}
		pw, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && pw == "" {
			return errors.New("no password on stdin")
		}
		if err := setPassword(db, args[1], strings.TrimRight(pw, "\r\n")); err != nil {
			return err
		}
		_, _ = db.Exec(`DELETE FROM sessions WHERE user_id=(SELECT id FROM users WHERE username=?)`, args[1])
		fmt.Printf("password set for %q\n", args[1])
		return nil
	case "delete":
		if len(args) != 2 {
			return errors.New("usage: user delete NAME")
		}
		_, err := db.Exec(`DELETE FROM users WHERE username=?`, args[1])
		return err
	}
	return fmt.Errorf("unknown user command %q", args[0])
}

func serve(cfg Config, db *sql.DB) {
	app := newApp(cfg, db)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var users int
	_ = db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&users)
	if users == 0 {
		log.Print("no users yet: create one with `./run.sh dashboard passwd` (or `dashboard user set NAME`)")
	}
	if cfg.Org == "" {
		log.Print("warning: ORG_NAME is not set; GitHub status and usage are disabled")
	}

	go app.collector.Loop(ctx)
	go app.housekeeping(ctx)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: log and task streams stay open.
	}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	log.Printf("listening on %s (version %s)", cfg.Listen, version)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
