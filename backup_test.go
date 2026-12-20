package main

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestBackupDirectories(t *testing.T) {
	for _, role := range []string{"sender", "receiver"} {
		t.Run(role, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(role, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			var cfg map[string]any
			if err = json.Unmarshal(raw, &cfg); err != nil {
				t.Fatal(err)
			}
			b := cfg["backup"].(map[string]any)
			if b["dir"] != defaultBackupDir {
				t.Fatal("template default", b["dir"])
			}
			b["enabled"] = true
			b["push_remote"] = true
			file := filepath.Join(t.TempDir(), "config.json")
			read := func() (settings, error) {
				data, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
				return readSettings(file)
			}
			delete(b, "dir")
			s, err := read()
			if err != nil || s.backupPath() != "/home/locsync-backup" {
				t.Fatal("default", err)
			}
			b["dir"] = "/srv/dumps/" + role + "/"
			s, err = read()
			if err != nil || s.backupPath() != "/srv/dumps/"+role {
				t.Fatal("custom", err)
			}
			for _, bad := range []string{"relative", "/", "/tmp/../www", "/home/wwwroot/db", "/home/wwwroot", "/home", "/tmp/\x00"} {
				b["dir"] = bad
				if _, err := read(); err == nil {
					t.Errorf("accepted unsafe directory %q", bad)
				}
			}
		})
	}
}

func TestRemoteBackupSettings(t *testing.T) {
	b := backupConfig{Enabled: true, Interval: 6, Keep: 3, PushRemote: true, RemoteKeep: 7}
	if err := b.validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*backupConfig){
		func(b *backupConfig) { b.Enabled = false },
		func(b *backupConfig) { b.RemoteKeep = 0 },
		func(b *backupConfig) { b.RemoteKeep = 36501 },
		func(b *backupConfig) { b.RemoteMaxMB = -1 },
	} {
		bad := b
		change(&bad)
		if bad.validate() == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	s, err := readSettings("sender/config.json")
	if err != nil || s.remoteBackups() {
		t.Fatal(err, s.Backup)
	}
	s.Backup = &b
	s.SourcePort = 21001
	s.Files.SourcePort = 21002
	for _, port := range []uint16{21001, 21002, 21003, 0} {
		b.SourcePort = port
		if (s.validateRole() == nil) != (port == 0 || port == 21003) {
			t.Fatal(port)
		}
	}
	r, err := readSettings("receiver/config.json")
	if err != nil || r.remoteBackups() {
		t.Fatal(err, r.Backup)
	}
	r.Backup = &b
	r.MaxConnections = 2
	if r.validateRole() == nil {
		t.Fatal("missing backup slot")
	}
	r.Files = nil
	if err = r.validateRole(); err != nil {
		t.Fatal(err)
	}
}

func TestBackupSchedule(t *testing.T) {
	b := backupConfig{Enabled: true, Keep: 7, Interval: 6}
	now := time.Date(2026, 1, 1, 18, 0, 0, 0, time.UTC)
	if b.validate() != nil || !b.next(now, time.Time{}).Equal(now) || !b.next(now, now.Add(-time.Hour)).Equal(now.Add(5*time.Hour)) {
		t.Fatal("interval")
	}
	b.Daily = "03:00+08:00"
	if b.validate() == nil {
		t.Fatal("ambiguous schedule")
	}
	b.Interval = 0
	if b.validate() != nil {
		t.Fatal("daily schedule")
	}
	for _, last := range []time.Time{{}, now.Add(-23 * time.Hour)} {
		if !b.next(now, last).Equal(now.Add(time.Hour)) {
			t.Fatal("wrong UTC offset")
		}
	}
	if !b.next(now.Add(2*time.Hour), now.Add(time.Hour)).Equal(now.Add(25 * time.Hour)) {
		t.Fatal("duplicate daily dump")
	}
	if b.next(now.Add(2*time.Hour), time.Time{}).After(now.Add(2 * time.Hour)) {
		t.Fatal("missed first daily backup")
	}
	for _, d := range []string{"", "25:00Z", "10:00", "10:00+08:60"} {
		b.Daily = d
		if b.validate() == nil {
			t.Fatal(d)
		}
	}
}

func TestBackupCycle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux dump stub")
	}
	node := t.TempDir()
	tool := filepath.Join(node, "dump")
	s := settings{NodeDir: node, Role: "sender", Backup: &backupConfig{Dir: filepath.Join(t.TempDir(), "daily"), Enabled: true, Interval: 6, Keep: 1}, Sync: &syncConfig{Tool: tool, MaxMB: 1, SnapshotTimeout: 5, Include: selection{"selected": {"one"}}}}
	s.Files = &fileConfig{Root: node}
	if _, err := s.backupDir(); err == nil {
		t.Fatal("allowed public path")
	}
	s.Files = nil
	dir, err := s.backupDir()
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "locsync-full-20000101T010000.000000000Z.sql.gz")
	other := filepath.Join(dir, "manual.sql.gz")
	for _, p := range []string{old, other} {
		if err = os.WriteFile(p, []byte("previous"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeTool := func(script string) {
		if err = os.WriteFile(tool, []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeTool("echo partial; exit 1")
	if _, err = s.backupCycle(); err == nil {
		t.Fatal("accepted failed dump")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatal("old archive removed or partial dump left")
	}
	writeTool(`test "$2" = "--all-databases" || exit 1
echo 'SELECT 1;'`)
	next, err := s.backupCycle()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("expired backup survived")
	}
	if _, err = os.Stat(other); err != nil {
		t.Fatal("manual backup removed")
	}
	last, err := latestBackup(dir)
	if err != nil || !next.Equal(last.Add(6*time.Hour)) {
		t.Fatal("timestamp not persisted")
	}
	f, err := os.Open(filepath.Join(dir, "locsync-full-"+last.Format(backupLayout)+".sql.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	data, err := io.ReadAll(gz)
	if err != nil || string(data) != "SELECT 1;\n" {
		t.Fatal("invalid archive")
	}
	writeTool("exit 1")
	if due, err := s.backupCycle(); err != nil || !due.Equal(next) {
		t.Fatal("restart repeated backup")
	}
	m := newMonitor(s)
	defer m.close()
	m.Lock()
	defer m.Unlock()
	if m.h.BackupDir != dir || m.h.LastBackup != last.Format(time.RFC3339) {
		t.Fatal("status lost backup history")
	}
}
