package main

import (
	"compress/gzip"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// A backup is a consistent copy of the SQLite database (VACUUM INTO works while the
// dashboard is running), gzipped, kept for the last BACKUP_KEEP days and, when Telegram is
// configured, sent there. The copy sent to Telegram has the users and sessions tables
// emptied: password hashes do not belong in a chat. A restore therefore needs
// `./run.sh dashboard passwd` for the users.

type BackupInfo struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	At       int64  `json:"at"`
	Telegram string `json:"telegram,omitempty"` // "sent", "not configured" or the error
}

type Backups struct {
	app *App
	mu  sync.Mutex // one backup at a time
}

func (b *Backups) dir() string { return filepath.Join(b.app.cfg.DataDir, "backups") }

const backupPrefix = "dashboard-"

// List returns the backups on disk, newest first.
func (b *Backups) List() []BackupInfo {
	ents, _ := os.ReadDir(b.dir())
	out := []BackupInfo{} // JSON [] not null
	for _, e := range ents {
		if e.IsDir() || !strings.HasPrefix(e.Name(), backupPrefix) || !strings.HasSuffix(e.Name(), ".db.gz") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			out = append(out, BackupInfo{Name: e.Name(), Size: fi.Size(), At: fi.ModTime().Unix()})
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Name > out[k].Name })
	return out
}

// vacuumInto writes a consistent copy of the live database to path.
func vacuumInto(ctx context.Context, db *sql.DB, path string) error {
	_ = os.Remove(path)
	_, err := db.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}

func gzipFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	if _, err := io.Copy(zw, in); err != nil {
		out.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// stripSecrets removes password hashes, two-factor secrets and login sessions from a database copy.
func stripSecrets(path string) error {
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		return err
	}
	defer db.Close()
	for _, q := range []string{`DELETE FROM sessions`, `DELETE FROM recovery_codes`, `DELETE FROM totp`, `DELETE FROM users`, `VACUUM`} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// Run makes a backup now. The returned info says whether Telegram got a copy.
func (b *Backups) Run(ctx context.Context, now time.Time) (BackupInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.app
	if err := os.MkdirAll(b.dir(), 0o700); err != nil {
		return BackupInfo{}, err
	}
	stamp := now.In(a.loc).Format("20060102-150405")
	name := backupPrefix + stamp + ".db.gz"
	tmp := filepath.Join(b.dir(), ".tmp-"+stamp+".db")
	defer os.Remove(tmp)
	if err := vacuumInto(ctx, a.db, tmp); err != nil {
		return BackupInfo{}, fmt.Errorf("copy database: %w", err)
	}
	final := filepath.Join(b.dir(), name)
	if err := gzipFile(tmp, final); err != nil {
		_ = os.Remove(final)
		return BackupInfo{}, fmt.Errorf("compress: %w", err)
	}
	fi, err := os.Stat(final)
	if err != nil {
		return BackupInfo{}, err
	}
	info := BackupInfo{Name: name, Size: fi.Size(), At: now.Unix()}

	// Keep the newest BACKUP_KEEP backups.
	keep := max(1, a.cfg.BackupKeep) // never delete the backup that was just made
	for i, old := range b.List() {
		if i >= keep {
			_ = os.Remove(filepath.Join(b.dir(), old.Name))
		}
	}

	// The copy for Telegram: same data, no secrets.
	if !a.alerts.n.telegramOn() {
		info.Telegram = "not configured"
	} else if err := b.sendToTelegram(ctx, tmp, stamp, now); err != nil {
		info.Telegram = err.Error()
	} else {
		info.Telegram = "sent"
	}
	kvSet(a.db, "backup:last", fmt.Sprintf("%d|%s|%s", now.Unix(), name, info.Telegram))
	return info, nil
}

func (b *Backups) sendToTelegram(ctx context.Context, full, stamp string, now time.Time) error {
	a := b.app
	safe := filepath.Join(b.dir(), ".tmp-safe-"+stamp+".db")
	defer os.Remove(safe)
	if err := copyFile(full, safe); err != nil {
		return err
	}
	if err := stripSecrets(safe); err != nil {
		return fmt.Errorf("prepare copy: %w", err)
	}
	gz := safe + ".gz"
	defer os.Remove(gz)
	if err := gzipFile(safe, gz); err != nil {
		return err
	}
	data, err := os.ReadFile(gz)
	if err != nil {
		return err
	}
	name := backupPrefix + stamp + "-data.db.gz"
	caption := fmt.Sprintf("Runner dashboard backup %s\n%d KB. Job history and activity log; no passwords, 2FA secrets or sessions.",
		now.In(a.loc).Format("2006-01-02 15:04"), len(data)>>10)
	_, err = a.alerts.n.SendFile(ctx, name, data, caption)
	return err
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// due says whether the daily backup should run now: it is past BACKUP_AT today and none was
// made today. A failed attempt is retried after an hour.
func (b *Backups) due(now time.Time) bool {
	a := b.app
	if a.cfg.BackupAt == "off" || a.cfg.BackupAt == "" {
		return false
	}
	at, err := time.Parse("15:04", a.cfg.BackupAt)
	if err != nil {
		return false
	}
	now = now.In(a.loc)
	todayAt := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, a.loc)
	if now.Before(todayAt) {
		return false
	}
	if last, ok := parseUnix(strings.SplitN(kvGet(a.db, "backup:last"), "|", 2)[0]); ok && !last.In(a.loc).Before(todayAt) {
		return false // already done since today's time
	}
	if tried, ok := parseUnix(kvGet(a.db, "backup:tried")); ok && now.Sub(tried) < time.Hour {
		return false
	}
	return true
}

// Loop runs the daily backup until ctx ends.
func (b *Backups) Loop(ctx context.Context) {
	if b.app.cfg.BackupAt == "off" {
		return
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		if !b.due(now) {
			continue
		}
		kvSet(b.app.db, "backup:tried", fmt.Sprint(now.Unix()))
		info, err := b.Run(ctx, now)
		if err != nil {
			log.Printf("backup: %v", err)
			b.app.alerts.Event(ctx, "backup:failed", "Dashboard backup failed", err.Error(), 6*time.Hour)
			continue
		}
		log.Printf("backup: %s (%d KB), telegram: %s", info.Name, info.Size>>10, info.Telegram)
		if info.Telegram != "sent" && info.Telegram != "not configured" {
			b.app.alerts.Event(ctx, "backup:telegram", "Backup was not sent to Telegram", info.Telegram, 12*time.Hour)
		}
	}
}
