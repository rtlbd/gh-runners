package main

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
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
-- One row per GitHub Actions job (every attempt), filled by the usage collector.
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
-- Workflow runs whose jobs are already stored (skip them on the next sync).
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
-- Two-factor sign-in: the TOTP secret (enabled=0 while the setup is not confirmed) and the
-- step of the last code that was accepted, so that a code works once.
CREATE TABLE IF NOT EXISTS totp(
  user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  secret TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0,
  last_step INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS recovery_codes(
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  code_hash TEXT NOT NULL,
  used_at INTEGER,
  PRIMARY KEY(user_id, code_hash)
);
-- Problems being tracked by the alert engine (so a restart does not repeat every alert).
CREATE TABLE IF NOT EXISTS alert_state(
  key TEXT PRIMARY KEY,
  title TEXT,
  text TEXT,
  since INTEGER NOT NULL,
  last_active INTEGER NOT NULL,
  fired_at INTEGER NOT NULL DEFAULT 0,
  last_sent INTEGER NOT NULL DEFAULT 0
);
-- Every alert that was raised, resolved or sent as an event, and whether it reached the channels.
CREATE TABLE IF NOT EXISTS alerts(
  id INTEGER PRIMARY KEY,
  at INTEGER NOT NULL,
  key TEXT,
  kind TEXT,
  title TEXT,
  text TEXT,
  sent TEXT,
  error TEXT
);
`

func openDB(dir string) (*sql.DB, error) {
	path := filepath.Join(dir, "dashboard.db")
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return db, nil
}

func kvGet(db *sql.DB, key string) string {
	var v string
	_ = db.QueryRow(`SELECT value FROM kv WHERE key=?`, key).Scan(&v)
	return v
}

func kvSet(db *sql.DB, key, val string) {
	_, _ = db.Exec(`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
}

func writeAudit(db *sql.DB, user, action, target, result string) {
	_, _ = db.Exec(`INSERT INTO audit(at,username,action,target,result) VALUES(?,?,?,?,?)`,
		time.Now().Unix(), user, action, target, result)
}
