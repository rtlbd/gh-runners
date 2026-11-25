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
	"path/filepath"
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

	CancelToken string  // Actions: read and write, only used by "Cancel run"
	HostedRate  float64 // USD per minute of a GitHub-hosted Linux runner, for the savings estimate
	USDToBDT    float64 // 0 = show dollars only

	BackupAt   string // "HH:MM" in TZ, or "off"
	BackupKeep int

	Alerts AlertConfig

	Require2FA bool   // every user must set up two-factor sign-in before using the dashboard
	TOTPIssuer string // name shown in the authenticator app

	AccessTeam string // Cloudflare Access: team domain, e.g. "acme" or "acme.cloudflareaccess.com"
	AccessAUD  string // ... and the application's AUD tag(s), comma separated
}

// AlertConfig says where alerts go and when they fire (see .env.example).
type AlertConfig struct {
	TelegramToken string
	TelegramChat  string
	TelegramAPI   string // https://api.telegram.org, overridden by tests
	DiscordURL    string
	WebhookURL    string
	Name          string // prefix for messages when several servers report to one chat

	Every       time.Duration // how often conditions are checked
	DiskPercent int
	MemPercent  int // host RAM in use for MemFor (0 = off)
	MemFor      time.Duration
	OfflineFor  time.Duration // a runner must stay down this long before it is reported
	StuckAfter  time.Duration // a job running longer than this is reported
	FailStreak  int           // this many failed runs of the same job in a row
	FailWindow  time.Duration // ... the last one not older than this
	Repeat      time.Duration // remind about a problem that is still there (0 = never)
	Resolved    bool          // also say when a problem is over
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

func envFloat(key string, def float64) float64 {
	if f, err := strconv.ParseFloat(env(key, ""), 64); err == nil && f >= 0 {
		return f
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
		HostedRate:   envFloat("HOSTED_RATE_USD", 0.008),
		USDToBDT:     envFloat("USD_TO_BDT", 122),
		BackupAt:     strings.ToLower(env("BACKUP_AT", "03:30")),
		BackupKeep:   max(1, envInt("BACKUP_KEEP", 7)),
		Alerts: AlertConfig{
			TelegramToken: env("TELEGRAM_BOT_TOKEN", ""),
			TelegramChat:  env("TELEGRAM_CHAT_ID", ""),
			TelegramAPI:   "https://api.telegram.org",
			DiscordURL:    env("DISCORD_WEBHOOK_URL", ""),
			WebhookURL:    env("ALERT_WEBHOOK_URL", ""),
			Name:          env("ALERT_NAME", ""),
			Every:         time.Minute,
			DiskPercent:   envInt("ALERT_DISK_PERCENT", 80),
			MemPercent:    envInt("ALERT_MEMORY_PERCENT", 90),
			MemFor:        time.Duration(envInt("ALERT_MEMORY_MINUTES", 5)) * time.Minute,
			OfflineFor:    time.Duration(envInt("ALERT_OFFLINE_MINUTES", 5)) * time.Minute,
			StuckAfter:    time.Duration(envFloat("ALERT_STUCK_HOURS", 6)*60) * time.Minute,
			FailStreak:    max(2, envInt("ALERT_FAIL_STREAK", 3)),
			FailWindow:    time.Duration(envInt("ALERT_FAIL_WINDOW_HOURS", 24)) * time.Hour,
			Repeat:        time.Duration(envInt("ALERT_REPEAT_HOURS", 6)) * time.Hour,
			Resolved:      env("ALERT_RESOLVED", "1") != "0",
		},
	}
	c.CancelToken = env("CANCEL_TOKEN", c.UsageToken)
	c.Require2FA = env("REQUIRE_2FA", "") == "1"
	c.TOTPIssuer = env("TOTP_ISSUER", "")
	c.AccessTeam = env("CF_ACCESS_TEAM_DOMAIN", "")
	c.AccessAUD = env("CF_ACCESS_AUD", "")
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
	if err != nil && newReserve(cfg.DataDir).Release("cannot open the database: "+err.Error()) {
		db, err = openDB(cfg.DataDir) // a full disk: the reserve gives SQLite room to start
	}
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
	case "backup":
		info, err := newApp(cfg, db).backups.Run(context.Background(), time.Now())
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fmt.Printf("%s (%d KB), Telegram: %s\n", filepath.Join(cfg.DataDir, "backups", info.Name), info.Size>>10, info.Telegram)
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintln(os.Stderr, "usage: dashboard [serve | backup | user set NAME | user count | user delete NAME | user 2fa-off NAME | version]")
		os.Exit(2)
	}
}

// userCmd manages dashboard users from the command line. The password is read from
// stdin so it never appears in the process list or shell history.
func userCmd(db *sql.DB, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: user set NAME | user count | user delete NAME | user 2fa-off NAME")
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
	case "2fa-off":
		if len(args) != 2 {
			return errors.New("usage: user 2fa-off NAME")
		}
		return turnOff2FA(db, args[1])
	}
	return fmt.Errorf("unknown user command %q", args[0])
}

func serve(cfg Config, db *sql.DB) {
	if err := validateAccessConfig(cfg.AccessTeam, cfg.AccessAUD); err != nil {
		log.Fatal(err)
	}
	app := newApp(cfg, db)
	if app.access != nil {
		log.Printf("Cloudflare Access is enforced (issuer %s): requests without its token are refused", app.access.issuer)
	}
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
	go app.alerts.Loop(ctx)
	go app.backups.Loop(ctx)
	app.reserve.Check()
	go app.reserve.Loop(ctx, func() {
		app.alerts.Event(ctx, "disk:full", "Server disk is full",
			"The dashboard gave back its 64 MB reserve so that it keeps working. Run Disk cleanup (Runners).", time.Hour)
	})
	if ch := app.alerts.Channels(); len(ch) > 0 {
		log.Printf("alerts go to: %s", strings.Join(ch, ", "))
	} else {
		log.Print("no alert channel configured (TELEGRAM_BOT_TOKEN + TELEGRAM_CHAT_ID, DISCORD_WEBHOOK_URL or ALERT_WEBHOOK_URL): alerts only show in the dashboard")
	}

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
