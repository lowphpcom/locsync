package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var exports sync.Mutex
var unitName = regexp.MustCompile("^locsync(-[a-zA-Z0-9_]+)?[.]service$")

func resolve(p string) (string, error) {
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, e := filepath.EvalSymlinks(p)
	if e == nil {
		return real, nil
	}
	if !os.IsNotExist(e) || filepath.Dir(p) == p {
		return "", e
	}
	if _, err := os.Lstat(p); err == nil {
		return "", e
	}
	parent, e := resolve(filepath.Dir(p))
	return filepath.Join(parent, filepath.Base(p)), e
}
func inside(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
func (s settings) isolate(path string) error {
	root, err := resolve(s.Files.Root)
	if err != nil {
		return err
	}
	node, err := resolve(s.NodeDir)
	if err != nil {
		return err
	}
	if inside(root, node) || inside(node, root) {
		return errors.New("node_dir and file root must not overlap")
	}
	for _, p := range []string{path, s.PeerCert} {
		if p == "" {
			continue
		}
		file, err := resolve(p)
		if err != nil {
			return err
		}
		if inside(root, file) {
			return errors.New("configuration and pairing must stay outside the file root")
		}
	}
	return nil
}
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}
func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

type health struct {
	SecondsSinceAck                               int64
	OldestBinlog                                  string
	Endpoint, SourceGTID                          string
	ObservedCaughtUp                              bool
	Mroonga                                       bool
	LocalDrift                                    bool
	Initialized                                   bool
	Blocked                                       string
	Role                                          string
	Generation                                    uint64
	PID                                           int
	Updated, Heartbeat                            int64
	Database, ReadGTID, AppliedGTID, CaptureError string
	Pending, QueueBytes                           int64
	Files                                         string
	Managed                                       int
	FileCommit                                    int64
	Backup, LastBackup                            string
	BackupDir                                     string
	RemoteBackup, LastRemoteBackup                string
	LastUnconfirmedRemoval                        string
	PendingBackups                                int
}
type monitor struct {
	sync.Mutex
	h    health
	path string
	stop chan struct{}
}

func newMonitor(s settings) *monitor {
	m := &monitor{path: filepath.Join(s.NodeDir, "status.json"), stop: make(chan struct{})}
	m.h = health{Endpoint: s.address(), Role: s.Role, Generation: s.Generation, PID: os.Getpid(), Database: "starting", Files: "disabled", Backup: "disabled", RemoteBackup: "disabled"}
	var prior health
	if readJSON(m.path, &prior) == nil && prior.Role == s.Role && prior.Generation == s.Generation {
		m.h.Heartbeat = prior.Heartbeat
		m.h.AppliedGTID = prior.AppliedGTID
		m.h.FileCommit = prior.FileCommit
		m.h.Managed = prior.Managed
		m.h.LastRemoteBackup = prior.LastRemoteBackup
		m.h.LastUnconfirmedRemoval = prior.LastUnconfirmedRemoval
	}
	if s.Backup != nil && s.Backup.Enabled {
		m.h.BackupDir = s.backupPath()
	}
	if s.remoteBackups() {
		m.h.RemoteBackup = "waiting"
		// Restore a previous acknowledgement only from this direction's directory.
		if _, ok := archiveTime(m.h.LastRemoteBackup); ok && s.Role == "receiver" {
			info, err := os.Lstat(filepath.Join(m.h.BackupDir, m.h.LastRemoteBackup))
			if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
				m.h.RemoteBackup = "stored"
			} else {
				m.h.LastRemoteBackup = ""
			}
		}
	}
	if s.Files != nil {
		m.h.Files = "waiting"
	}
	if s.Role == "sender" && s.Backup != nil && s.Backup.Enabled {
		m.h.Backup = "waiting"
		if last, e := latestBackup(m.h.BackupDir); e == nil && !last.IsZero() {
			m.h.LastBackup = last.Format(time.RFC3339)
		}
	}
	m.flush()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-tick.C:
				m.flush()
			}
		}
	}()
	return m
}
func (m *monitor) close() { close(m.stop) }
func (m *monitor) update(f func(*health)) {
	if m == nil {
		return
	}
	m.Lock()
	defer m.Unlock()
	f(&m.h)
}
func (m *monitor) flush() {
	m.Lock()
	defer m.Unlock()
	m.h.Updated = time.Now().Unix()
	if err := writeJSON(m.path, m.h); err != nil {
		log.Print("status: ", err)
	}
}
func (m *monitor) ack(pos string) {
	m.update(func(h *health) { h.Database = "connected"; h.AppliedGTID = pos; h.Heartbeat = time.Now().Unix() })
}
func (m *monitor) files(n int) {
	m.update(func(h *health) { h.Files = "committed"; h.FileCommit = time.Now().Unix(); h.Managed = n })
}
func (s settings) inspect(action string) error {
	var h health
	if err := readJSON(filepath.Join(s.NodeDir, "status.json"), &h); err != nil {
		return err
	}
	if s.Reverse != nil {
		s = s.atGeneration(h.Generation)
	}
	if s.Sync == nil || s.Generation != h.Generation || s.Role != h.Role {
		return errors.New("status does not match local configuration")
	}
	if action == "verify" {
		return s.verifyPeer()
	}
	live := time.Now().Unix()-h.Updated <= 4 && h.Updated <= time.Now().Unix()
	h.SecondsSinceAck = -1
	if h.Heartbeat > 0 {
		h.SecondsSinceAck = time.Now().Unix() - h.Heartbeat
	}
	if !live {
		h.Database = "stale: " + h.Database
	}
	if s.Role == "sender" && live {
		db, err := s.Sync.connect()
		if err == nil {
			h.SourceGTID, err = binlogHead(db)
			if rows, e := query(db, "SHOW BINARY LOGS"); e == nil && len(rows) > 0 {
				h.OldestBinlog = rows[0][0]
			}
			db.Close()
		}
		if err != nil {
			h.CaptureError = err.Error()
		}
	}
	h.ObservedCaughtUp = live && !h.LocalDrift && h.Database == "connected" && h.Blocked == "" && h.Pending == 0 && h.CaptureError == "" && equalPosition(h.AppliedGTID, h.SourceGTID) && time.Now().Unix()-h.Heartbeat <= int64(3*s.TimeoutSeconds)
	data, _ := json.MarshalIndent(h, "", "  ")
	fmt.Println(string(data))
	if h.LocalDrift || !live || !h.Initialized || h.Blocked != "" || h.Database != "connected" || time.Now().Unix()-h.Heartbeat > int64(3*s.TimeoutSeconds) || h.CaptureError != "" || strings.HasPrefix(h.Backup, "failed") || strings.HasPrefix(h.RemoteBackup, "failed") || s.Files != nil && h.Files != "committed" {
		return errors.New("not healthy")
	}
	return nil
}
