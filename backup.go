package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

type backupConfig struct {
	MaxMB    int64  `json:"max_total_mb,omitempty"`
	Enabled  bool   `json:"enabled"`
	Interval int    `json:"interval_hours,omitempty"`
	Daily    string `json:"daily_at,omitempty"`
	Keep     int    `json:"keep_days"`
}

const dailyLayout = "15:04Z07:00"
const backupLayout = "20060102T150405.000000000Z"

func (b backupConfig) validate() error {
	if !b.Enabled {
		return nil
	}
	if b.MaxMB < 0 || b.MaxMB > 1<<30 {
		return errors.New("invalid max_total_mb")
	}
	if b.Keep < 1 || b.Keep > 36500 {
		return errors.New("backup.keep_days must be 1..36500")
	}
	if b.Daily != "" {
		t, err := time.Parse(dailyLayout, b.Daily)
		if err != nil || b.Interval != 0 || t.Format(dailyLayout) != b.Daily {
			return errors.New("use either backup.daily_at (03:00+08:00 or 03:00Z) or interval_hours")
		}
	} else if b.Interval < 1 || b.Interval > 8760 {
		return errors.New("backup.interval_hours must be 1..8760")
	}
	return nil
}

// Schedule from successful archive timestamps so restarts do not reset the interval.
func (b backupConfig) next(now, last time.Time) time.Time {
	if b.Daily == "" {
		if last.IsZero() {
			return now
		}
		return last.Add(time.Duration(b.Interval) * time.Hour)
	}
	t, _ := time.Parse(dailyLayout, b.Daily)
	_, offset := t.Zone()
	zone := time.FixedZone("", offset)
	y, m, d := now.In(zone).Date()
	today := time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, zone)
	if !last.IsZero() && last.Before(today.Add(-24*time.Hour)) {
		return now
	}
	if last.Before(today) {
		return today
	}
	return today.Add(24 * time.Hour)
}

func (s settings) backupDir() (string, error) {
	dir := filepath.Join(s.NodeDir, "backups")
	if s.Files != nil {
		if err := s.isolate(""); err != nil {
			return "", err
		}
	}
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("expected a private backups directory (0700)")
	}
	return dir, nil
}

// Only files published under our exact timestamp format count as completed backups.
func backupHistory(dir string, cutoff time.Time) (time.Time, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, err
	}
	var last time.Time
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		stamp, err := time.Parse("locsync-full-"+backupLayout+".sql.gz", entry.Name())
		if err != nil || "locsync-full-"+stamp.Format(backupLayout)+".sql.gz" != entry.Name() {
			continue
		}
		if stamp.Before(cutoff) {
			if err = os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return last, err
			}
		} else if stamp.After(last) {
			last = stamp
		}
	}
	return last, nil
}

func (s settings) fullBackup(dir string) (time.Time, error) {
	exports.Lock()
	defer exports.Unlock()
	if err := space(filepath.Join(dir, "dump"), s.Reserve); err != nil {
		return time.Time{}, err
	}
	partials, _ := filepath.Glob(filepath.Join(dir, ".locsync-dump-*"))
	for _, p := range partials {
		if info, e := os.Lstat(p); e == nil && info.Mode().IsRegular() {
			os.Remove(p)
		}
	}
	f, err := os.CreateTemp(dir, ".locsync-dump-*")
	if err != nil {
		return time.Time{}, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.Sync.SnapshotTimeout)*time.Second)
	defer cancel()
	w := &dumpWriter{zip: gzip.NewWriter(f), file: f, reserve: s.Reserve, limit: s.Sync.MaxMB << 20}
	if err = s.tool(ctx, nil, w, "--all-databases", "--single-transaction", "--quick", "--hex-blob", "--default-character-set=utf8mb4", "--routines", "--events", "--triggers", "--flush-privileges"); err != nil {
		return time.Time{}, fmt.Errorf("mariadb-dump: %w", err)
	}
	if err = w.zip.Close(); err != nil {
		return time.Time{}, err
	}
	if len(w.tail) == 0 {
		return time.Time{}, errors.New("empty SQL dump")
	}
	if off, e := f.Seek(0, io.SeekCurrent); e != nil || off > w.limit {
		return time.Time{}, errors.New("backup exceeds max_snapshot_mb")
	}
	if err = f.Sync(); err != nil {
		return time.Time{}, err
	}
	if _, err = f.Seek(0, 0); err != nil {
		return time.Time{}, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return time.Time{}, err
	}
	_, err = io.Copy(io.Discard, gz)
	gz.Close()
	if err != nil {
		return time.Time{}, err
	}
	if err = f.Close(); err != nil {
		return time.Time{}, err
	}
	stamp := time.Now().UTC()
	path := filepath.Join(dir, "locsync-full-"+stamp.Format(backupLayout)+".sql.gz")
	if err = os.Rename(f.Name(), path); err != nil {
		return time.Time{}, err
	}
	if err = syncDir(dir); err != nil {
		return time.Time{}, err
	}
	log.Printf("backup completed: %s", path)
	return stamp, nil
}

func (s settings) backupCycle() (time.Time, error) {
	dir, err := s.backupDir()
	if err != nil {
		return time.Time{}, err
	}
	last, err := backupHistory(dir, time.Time{})
	if err != nil {
		return time.Time{}, err
	}
	now := time.Now()
	due := s.Backup.next(now, last)
	if due.After(now) {
		return due, nil
	}
	done, err := s.fullBackup(dir)
	if err != nil {
		return time.Time{}, err
	}
	if _, err = backupHistory(dir, done.Add(-time.Duration(s.Backup.Keep)*24*time.Hour)); err != nil {
		log.Printf("backup cleanup: %v", err)
	}
	s.state.update(func(h *health) { h.LastBackup = done.Format(time.RFC3339) })
	if s.Backup.MaxMB > 0 {
		if err := trimArchives(dir, s.Backup.MaxMB<<20, done); err != nil {
			return time.Time{}, err
		}
	}
	return s.Backup.next(done, done), nil
}

func (s settings) scheduleBackups(stop <-chan struct{}) {
	for {
		next, err := s.backupCycle()
		if err != nil {
			s.state.update(func(h *health) { h.Backup = "failed: " + err.Error() })
			log.Printf("backup failed: %v; retry in 5 minutes", err)
			next = time.Now().Add(5 * time.Minute)
		} else {
			s.state.update(func(h *health) { h.Backup = "next " + next.Format(time.RFC3339) })
			log.Printf("next full backup: %s", next.Format(time.RFC3339))
		}
		select {
		case <-stop:
			return
		case <-time.After(time.Until(next)):
		}
	}
}
func trimArchives(dir string, limit int64, done time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() > entries[j].Name() })
	var used int64
	for _, e := range entries {
		stamp, err := time.Parse("locsync-full-"+backupLayout+".sql.gz", e.Name())
		if err != nil || !e.Type().IsRegular() || stamp.After(done) || e.Name() != "locsync-full-"+stamp.Format(backupLayout)+".sql.gz" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		used += info.Size()
		if used > limit && !stamp.Equal(done) {
			if err = os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return syncDir(dir)
}
