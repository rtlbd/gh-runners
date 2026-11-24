package main

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// firstSchema is the database of the first dashboard release, exactly as it was written then.
// An update must open such a database, keep everything in it and only add what is new.
const firstSchema = `
CREATE TABLE IF NOT EXISTS users(
  id INTEGER PRIMARY KEY,
  username TEXT UNIQUE NOT NULL,
  pass_hash BLOB NOT NULL,
  salt BLOB NOT NULL,
  iterations INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions(
  token_hash TEXT PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  ip TEXT,
  ua TEXT
);
CREATE TABLE IF NOT EXISTS jobs(
  job_id INTEGER PRIMARY KEY,
  run_id INTEGER,
  repo TEXT NOT NULL,
  workflow TEXT,
  job TEXT,
  runner TEXT,
  conclusion TEXT,
  self_hosted INTEGER NOT NULL DEFAULT 1,
  started_at INTEGER NOT NULL,
  completed_at INTEGER NOT NULL,
  seconds REAL NOT NULL,
  url TEXT
);
CREATE INDEX IF NOT EXISTS jobs_started ON jobs(started_at);
CREATE INDEX IF NOT EXISTS jobs_repo ON jobs(repo);
CREATE TABLE IF NOT EXISTS runs_seen(
  run_id INTEGER PRIMARY KEY,
  attempt INTEGER NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS audit(
  id INTEGER PRIMARY KEY,
  at INTEGER NOT NULL,
  username TEXT,
  action TEXT,
  target TEXT,
  result TEXT
);
CREATE TABLE IF NOT EXISTS kv(key TEXT PRIMARY KEY, value TEXT);
`

func tableNames(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		out[n] = true
	}
	return out
}

func rowCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	return n
}

func TestUpdateKeepsAnExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	// 1. A database as the first release left it, with a user, a session, jobs and history.
	old, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "dashboard.db")+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(firstSchema); err != nil {
		t.Fatal(err)
	}
	if err := setPassword(old, "admin", "super-secret"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO sessions(token_hash,user_id,created_at,expires_at) VALUES('tok',1,1,9999999999)`,
		`INSERT INTO jobs(job_id,run_id,repo,workflow,job,runner,conclusion,self_hosted,started_at,completed_at,seconds,url) VALUES(1,1,'web','CI','Unit','runner-1','success',1,100,160,60,'u1')`,
		`INSERT INTO jobs(job_id,run_id,repo,workflow,job,runner,conclusion,self_hosted,started_at,completed_at,seconds,url) VALUES(2,2,'core','CI','Build','runner-2','failure',1,200,500,300,'u2')`,
		`INSERT INTO runs_seen(run_id,attempt,updated_at) VALUES(1,1,'2026-11-01T00:00:00Z')`,
		`INSERT INTO kv(key,value) VALUES('sync:web','2026-11-20T00:00:00Z')`,
	} {
		if _, err := old.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	writeAudit(old, "admin", "scale", "runner-3", "ok")
	before := tableNames(t, old)
	old.Close()
	for _, n := range []string{"totp", "recovery_codes", "alert_state", "alerts"} {
		if before[n] {
			t.Fatalf("the old database should not have %s", n)
		}
	}

	// 2. The new version opens it (twice: starting again must change nothing).
	for i := 0; i < 2; i++ {
		db, err := openDB(dir)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		// everything that was there is still there
		for table, want := range map[string]int{"users": 1, "sessions": 1, "jobs": 2, "runs_seen": 1, "audit": 1} {
			if got := rowCount(t, db, table); got != want {
				t.Fatalf("open %d: %s has %d rows, want %d", i, table, got, want)
			}
		}
		if kvGet(db, "sync:web") != "2026-11-20T00:00:00Z" {
			t.Fatalf("open %d: the old kv entry is gone", i)
		}
		// the new tables are there and empty
		have := tableNames(t, db)
		for _, n := range []string{"totp", "recovery_codes", "alert_state", "alerts"} {
			if !have[n] || (i == 0 && rowCount(t, db, n) != 0) { // the 2nd pass follows our own writes
				t.Fatalf("open %d: new table %s missing or not empty", i, n)
			}
		}
		// the old password and the old session still work
		if _, ok := checkPassword(db, "admin", "super-secret"); !ok {
			t.Fatalf("open %d: the old password no longer works", i)
		}
		app := newApp(Config{DockerSock: "/nonexistent", Project: "gh-runners", RunnersDir: t.TempDir(), DataDir: dir, SessionTTL: time.Hour, SyncEvery: time.Hour, BackupKeep: 7, BackupAt: "03:30"}, db)
		var uid int64
		if err := db.QueryRow(`SELECT user_id FROM sessions WHERE token_hash='tok'`).Scan(&uid); err != nil || uid != 1 {
			t.Fatalf("open %d: the old session is gone", i)
		}
		// the old history shows up in the minutes and the savings (visibility unknown: counted as private)
		u, err := computeUsage(db, time.Unix(1000, 0), time.UTC, 30, false)
		if err != nil || u.All.Jobs != 2 || u.All.Seconds != 360 {
			t.Fatalf("open %d: usage from old data: %+v %v", i, u.All, err)
		}
		sv, err := computeSavings(db, time.Unix(1000, 0), time.UTC, 0.008, 122)
		if err != nil || sv.All.Minutes != 1+5 || len(sv.ByRepo) != 2 {
			t.Fatalf("open %d: savings from old data: %+v %v", i, sv, err)
		}
		// and the new features work on top of the old data
		if i == 0 {
			if _, err := app.beginTOTP(1); err != nil {
				t.Fatal(err)
			}
			info, err := app.backups.Run(t.Context(), time.Now())
			if err != nil || info.Size == 0 {
				t.Fatalf("backup of the old database: %+v %v", info, err)
			}
			if got := app.backups.List(); len(got) != 1 {
				t.Fatalf("backups: %v", got)
			}
		}
		db.Close()
	}
}
