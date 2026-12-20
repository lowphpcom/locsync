package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const defaultBackupDir = "/home/locsync-backup"

type backupConfig struct {
	Dir         string `json:"dir,omitempty"`
	PushRemote  bool   `json:"push_remote,omitempty"`
	RemoteKeep  int    `json:"remote_keep_days,omitempty"`
	RemoteMaxMB int64  `json:"remote_max_total_mb,omitempty"`
	SourcePort  uint16 `json:"source_port,omitempty"`
	MaxMB       int64  `json:"max_total_mb,omitempty"`
	Enabled     bool   `json:"enabled"`
	Interval    int    `json:"interval_hours,omitempty"`
	Daily       string `json:"daily_at,omitempty"`
	Keep        int    `json:"keep_days"`
}

const dailyLayout = "15:04Z07:00"
const backupLayout = "20060102T150405.000000000Z"

func (s settings) remoteBackups() bool {
	return s.Backup != nil && s.Backup.Enabled && s.Backup.PushRemote
}

func (b backupConfig) validate() error {
	if b.Dir != "" && (!path.IsAbs(b.Dir) || b.Dir == "/" || path.Clean(b.Dir) != b.Dir || strings.ContainsRune(b.Dir, 0)) {
		return errors.New("backup.dir must be an absolute, clean Linux directory other than /")
	}
	if b.PushRemote && (!b.Enabled || b.RemoteKeep < 1 || b.RemoteKeep > 36500 || b.RemoteMaxMB < 0 || b.RemoteMaxMB > 1<<30) {
		return errors.New("backup.push_remote requires enabled, remote_keep_days (1..36500) and valid remote_max_total_mb")
	}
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

// Even generations use the original direction. Keep the opposite direction
// separate so a promoted receiver never schedules, expires or sends back a
// received dump as if it were a local export.
func (s settings) backupPath() string {
	if s.Generation%2 == 1 {
		return filepath.Join(s.Backup.Dir, "reverse")
	}
	return s.Backup.Dir
}

func (s settings) checkBackupDir() error {
	dir, err := resolve(s.Backup.Dir)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(s.Backup.Dir)
	if err != nil || dir != abs {
		return errors.New("backup.dir must not contain symlinks")
	}
	paths := []string{s.NodeDir}
	if s.Files != nil {
		paths = append(paths, s.Files.Root)
	}
	for _, path := range paths {
		other, err := resolve(path)
		if err != nil {
			return err
		}
		if inside(other, dir) || inside(dir, other) {
			return errors.New("backup.dir must not overlap node_dir or files.root")
		}
	}
	return nil
}

func privateBackupDir(dir string) error {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		if err = syncDir(filepath.Dir(dir)); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || !ownsBackupDir(info) {
		return fmt.Errorf("expected a service-owned backup directory (0700): %s", dir)
	}
	return nil
}

func (s settings) backupDir() (string, error) {
	if s.Files != nil {
		if err := s.isolate(s.configPath); err != nil {
			return "", err
		}
	}
	if err := s.checkBackupDir(); err != nil {
		return "", err
	}
	if err := privateBackupDir(s.Backup.Dir); err != nil {
		return "", err
	}
	dir := s.backupPath()
	if dir != s.Backup.Dir {
		if err := privateBackupDir(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

const archiveLayout = "locsync-full-" + backupLayout + ".sql.gz"

func archiveTime(name string) (time.Time, bool) {
	stamp, err := time.Parse(archiveLayout, name)
	return stamp, err == nil && stamp.Format(archiveLayout) == name
}

type backupFile struct {
	os.FileInfo
	stamp time.Time
}

// os.ReadDir sorts the canonical UTC names oldest first.
func listBackups(dir string) ([]backupFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []backupFile
	for _, entry := range entries {
		stamp, ok := archiveTime(entry.Name())
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			files = append(files, backupFile{info, stamp})
		}
	}
	return files, nil
}

func latestBackup(dir string) (time.Time, error) {
	files, err := listBackups(dir)
	if err != nil || len(files) == 0 {
		return time.Time{}, err
	}
	return files[len(files)-1].stamp, nil
}

func (s settings) fullBackup(dir string) (time.Time, error) {
	exports.Lock()
	defer exports.Unlock()
	if err := space(filepath.Join(dir, "dump"), s.Reserve); err != nil {
		return time.Time{}, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".locsync-dump-") && entry.Type().IsRegular() {
			os.Remove(filepath.Join(dir, entry.Name()))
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
	path := filepath.Join(dir, stamp.Format(archiveLayout))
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
	last, err := latestBackup(dir)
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
	s.state.update(func(h *health) { h.LastBackup = done.Format(time.RFC3339) })
	// Cleanup stays independent of the link, even during a long outage.
	err = s.trimArchives(dir, done, false)
	signalQueue(s.backupWake)
	if err != nil {
		return time.Time{}, fmt.Errorf("local backup retention: %w", err)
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

func (s settings) trimArchives(dir string, now time.Time, remote bool) error {
	files, err := listBackups(dir)
	if err != nil {
		return err
	}
	keep, limit := s.Backup.Keep, s.Backup.MaxMB<<20
	if remote {
		// Age incoming files by local publication time, never a peer's clock.
		keep, limit = s.Backup.RemoteKeep, s.Backup.RemoteMaxMB<<20
		sort.SliceStable(files, func(i, j int) bool {
			return files[i].ModTime().Before(files[j].ModTime())
		})
	}
	cutoff := now.Add(-time.Duration(keep) * 24 * time.Hour)
	var used int64
	for i := len(files) - 1; i >= 0; i-- {
		f := files[i]
		stamp := f.stamp
		if remote {
			stamp = f.ModTime()
		}
		used += f.Size()
		if i == len(files)-1 || (!stamp.Before(cutoff) && (limit == 0 || used <= limit)) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, f.Name())); err != nil {
			return err
		}
		if !remote && s.out != nil {
			if err := s.forgetBackup(f); err != nil {
				return err
			}
		}
	}
	return syncDir(dir)
}
