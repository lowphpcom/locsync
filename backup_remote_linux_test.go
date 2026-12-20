package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type backupPair struct {
	sender, receiver settings
	client, server   *tls.Config
}

func newBackupPair(t *testing.T, gen uint64) *backupPair {
	t.Helper()
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	mustBackup(t, initNode("sender", a))
	mustBackup(t, initNode("receiver", b))
	reverse := gen%2 != 0
	if reverse {
		a, b = b, a
	}
	node := func(dir, peer, role string) (settings, *tls.Config) {
		cfg, rot, err := directionTLS(dir, filepath.Join(peer, "node.crt"), role == "receiver", defaultPolicy(), reverse)
		mustBackup(t, err)
		s := settings{NodeDir: dir, Role: role, Generation: gen, TimeoutSeconds: 3,
			Sync:       &syncConfig{MaxMB: 8, SnapshotTimeout: 5, Retry: 1, Tool: "/no/database/tool"},
			Backup:     &backupConfig{Dir: dir + "-archives", Enabled: true, Interval: 6, Keep: 3, PushRemote: true, RemoteKeep: 7},
			backupPeer: rot.peerID, state: &monitor{stop: make(chan struct{})},
			backupWake: make(chan struct{}, 1)}
		s.configureChannels(cfg)
		return s, cfg
	}
	s, c := node(a, b, "sender")
	r, d := node(b, a, "receiver")
	s.out = openBackupSpool(t, s)
	return &backupPair{s, r, s.onlyChannel(c, backupProtocol), d}
}

func openBackupSpool(t *testing.T, s settings) *spool {
	t.Helper()
	q, err := s.openSpool()
	mustBackup(t, err)
	t.Cleanup(func() { q.db.Close() })
	return q
}

func mustBackup(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A real TCP/mTLS connection on a fresh loopback port for every attempt.
// Both ends use intentionally unusable MariaDB paths.
func (p *backupPair) listen(t *testing.T) <-chan error {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	mustBackup(t, err)
	t.Cleanup(func() { ln.Close() })
	mustBackup(t, ln.SetDeadline(time.Now().Add(5*time.Second)))
	p.sender.TargetHost = "127.0.0.1"
	p.sender.TargetPort = uint16(ln.Addr().(*net.TCPAddr).Port)
	done := make(chan error, 1)
	go func() {
		defer ln.Close()
		raw, err := ln.Accept()
		if err == nil {
			c := tls.Server(raw, p.server)
			defer c.Close()
			c.SetDeadline(time.Now().Add(3 * time.Second))
			err = c.Handshake()
			if err == nil && c.ConnectionState().NegotiatedProtocol != p.receiver.channel(backupProtocol) {
				err = errors.New("wrong protocol")
			}
			if err == nil {
				w := wire{c, 3 * time.Second}
				if err = p.receiver.receiveBackup(w); err != nil {
					_ = w.send(message{Kind: "error", Problem: err.Error()})
				}
			}
		}
		done <- err
	}()
	return done
}

func (p *backupPair) transfer(t *testing.T, a archive, data []byte, wantOffset int64, success bool) {
	t.Helper()
	done := p.listen(t)
	c, err := tls.Dial("tcp", p.sender.address(), p.client)
	mustBackup(t, err)
	defer c.Close()
	w := wire{c, 3 * time.Second}
	mustBackup(t, w.send(message{Kind: "backup", Archive: &a}))
	offset, err := w.expect("offset")
	if wantOffset < 0 {
		if err == nil {
			t.Fatal("invalid backup offer accepted")
		}
	} else {
		mustBackup(t, err)
		if offset.Offset != wantOffset || offset.Key != a.Hash {
			t.Fatal("bad resume", offset)
		}
		_, err = c.Write(data)
		mustBackup(t, err)
		if int64(len(data))+wantOffset == a.Size {
			ack, e := w.expect("stored")
			if (e == nil) != success || success && (ack.Archive == nil || *ack.Archive != a) {
				t.Fatal(ack, e)
			}
		}
	}
	c.Close()
	if err = <-done; (err == nil) != success {
		t.Fatal(err)
	}
}

func sampleBackup(t *testing.T, stamp time.Time) (archive, []byte) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write([]byte("SELECT 1;\n"))
	mustBackup(t, err)
	mustBackup(t, gz.Close())
	return archive{Key: stamp.UTC().Format(archiveLayout), Hash: fmt.Sprintf("%x", sha256.Sum256(buf.Bytes())), Size: int64(buf.Len())}, buf.Bytes()
}

func TestRemoteBackupResumeAndIntegrity(t *testing.T) {
	p := newBackupPair(t, 0)
	a, data := sampleBackup(t, time.Now())
	file := filepath.Join(p.receiver.Backup.Dir, a.Key)
	p.transfer(t, a, data[:10], 0, false)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("published partial")
	}
	corrupt := bytes.Clone(data[10:])
	corrupt[0] ^= 1
	p.transfer(t, a, corrupt, 10, false)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("published corrupt data")
	}
	bad := a
	bad.Hash = fmt.Sprintf("%x", sha256.Sum256(make([]byte, len(data))))
	p.transfer(t, bad, make([]byte, len(data)), 0, false)
	p.transfer(t, a, data[:12], 0, false)
	p.transfer(t, a, data[12:], 12, true)
	before, err := os.Stat(file)
	mustBackup(t, err)
	p.transfer(t, a, nil, a.Size, true) // delivery confirmation lost
	p.transfer(t, bad, nil, a.Size, false)
	after, err := os.Stat(file)
	mustBackup(t, err)
	got, err := os.ReadFile(file)
	mustBackup(t, err)
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || !bytes.Equal(got, data) || after.Mode().Perm() != 0600 {
		t.Fatal("retry changed archive")
	}
	for _, edit := range []func(*archive){
		func(a *archive) { a.Key = "../" + a.Key },
		func(a *archive) { a.Key = "manual.sql.gz" },
		func(a *archive) { a.Hash = strings.Repeat("z", 64) },
		func(a *archive) { a.Size = 9 << 20 },
		func(a *archive) { a.Size = -1 },
		func(a *archive) { a.GTID = "0-1-1" },
	} {
		bad = a
		edit(&bad)
		p.transfer(t, bad, nil, -1, false)
	}
}

func TestBackupDeliveryAndReceipts(t *testing.T) {
	for _, gen := range []uint64{0, 1, 2} {
		t.Run(fmt.Sprint(gen), func(t *testing.T) {
			p := newBackupPair(t, gen)
			s := &p.sender
			dir, err := s.backupDir()
			mustBackup(t, err)
			a, data := sampleBackup(t, time.Now())
			mustBackup(t, os.WriteFile(filepath.Join(dir, a.Key), data, 0600))
			otherDirection := *s
			otherDirection.Role = "receiver"
			otherDirection.Generation ^= 1
			inbound, err := otherDirection.backupDir()
			mustBackup(t, err)
			if dir == inbound || (gen%2 == 0) != (dir == s.Backup.Dir) {
				t.Fatal("backup directions not isolated", gen, dir, inbound)
			}
			other, _ := sampleBackup(t, time.Now().Add(-time.Hour))
			mustBackup(t, os.WriteFile(filepath.Join(inbound, other.Key), data, 0600))
			q, err := s.pendingBackups(dir)
			if err != nil || len(q) != 1 || q[0].Name() != a.Key {
				t.Fatal("unexpected pending", q, err)
			}
			p.transfer(t, a, data[:7], 0, false)
			done := p.listen(t)
			mustBackup(t, s.pushPending(p.client, &backupDigest{}))
			mustBackup(t, <-done)
			if s.state.h.PendingBackups != 0 || s.state.h.LastRemoteBackup != a.Key || p.receiver.state.h.LastRemoteBackup != a.Key {
				t.Fatal("missing confirmation")
			}
			got, err := os.ReadFile(filepath.Join(p.receiver.backupPath(), a.Key))
			if err != nil || !bytes.Equal(data, got) {
				t.Fatal("content mismatch", err)
			}
			mustBackup(t, s.out.db.Close())
			s.out = openBackupSpool(t, *s)
			mustBackup(t, s.pushPending(p.client, &backupDigest{})) // no server, no resend after restart
			s.backupPeer[0] ^= 1
			q, err = s.pendingBackups(dir)
			if err != nil || len(q) != 1 {
				t.Fatal("incorrect peer receipt", err)
			}
		})
	}
}

func TestRemoteBackupOptIn(t *testing.T) {
	p := newBackupPair(t, 0)
	checkPair(t, p.client, p.server, true)
	p.receiver.Generation = 1
	p.receiver.configureChannels(p.server)
	checkPair(t, p.client, p.server, false)
	p.receiver.Generation = 0
	p.receiver.Backup.PushRemote = false
	p.receiver.configureChannels(p.server)
	checkPair(t, p.client, p.server, false)
}

func TestReceiverStatusAfterBackupMove(t *testing.T) {
	p := newBackupPair(t, 0)
	a, data := sampleBackup(t, time.Now())
	p.transfer(t, a, data, 0, true)
	s := p.receiver
	previous := health{Role: s.Role, LastRemoteBackup: a.Key}
	mustBackup(t, writeJSON(filepath.Join(s.NodeDir, "status.json"), previous))
	old := s.Backup.Dir
	s.Backup.Dir = old + "-moved"
	mustBackup(t, os.Rename(old, s.Backup.Dir))
	check := func(wantState, wantName string) {
		t.Helper()
		m := newMonitor(s)
		defer m.close()
		m.Lock()
		defer m.Unlock()
		if m.h.BackupDir != s.Backup.Dir || m.h.RemoteBackup != wantState || m.h.LastRemoteBackup != wantName {
			t.Fatal("wrong receiver status", m.h)
		}
	}
	check("stored", a.Key)
	s.Backup.Dir = old
	check("waiting", "")
}

func TestPrivateBackupDirectory(t *testing.T) {
	root := t.TempDir()
	s := settings{NodeDir: filepath.Join(root, "node"), Files: &fileConfig{Root: filepath.Join(root, "web")}, Backup: &backupConfig{Enabled: true}}
	public := filepath.Join(root, "public")
	mustBackup(t, os.Mkdir(public, 0700))
	mustBackup(t, os.Chmod(public, 0755))
	link := filepath.Join(root, "link")
	mustBackup(t, os.Symlink(public, link))
	for _, invalid := range []string{root, s.NodeDir, filepath.Join(s.NodeDir, "db"), s.Files.Root, public, link, filepath.Join(link, "private")} {
		s.Backup.Dir = invalid
		if _, err := s.backupDir(); err == nil {
			t.Fatal("unsafe backup directory", invalid)
		}
	}
	s.Backup.Dir = filepath.Join(root, "nested", "archives")
	dir, err := s.backupDir()
	mustBackup(t, err)
	info, err := os.Stat(dir)
	mustBackup(t, err)
	if dir != s.Backup.Dir || info.Mode().Perm() != 0700 {
		t.Fatal("wrong directory or permissions", dir, info.Mode())
	}
	s.Generation = 1
	mustBackup(t, os.Symlink(public, s.backupPath()))
	if _, err = s.backupDir(); err == nil {
		t.Fatal("followed a reverse directory symlink")
	}
}

func TestBackupRetentionAndDiskReserve(t *testing.T) {
	p := newBackupPair(t, 0)
	r, s := p.receiver, p.sender
	now := time.Now().UTC()
	dir, err := r.backupDir()
	mustBackup(t, err)
	add := func(dir string, stamp, received time.Time) string {
		name := filepath.Join(dir, stamp.Format(archiveLayout))
		mustBackup(t, os.WriteFile(name, make([]byte, 600<<10), 0600))
		mustBackup(t, os.Chtimes(name, received, received))
		return name
	}
	old := add(dir, now.Add(-time.Hour), now.Add(-8*24*time.Hour))
	recent := add(dir, now.Add(-10*24*time.Hour), now.Add(-time.Hour))
	fresh := add(dir, now, now)
	manual := filepath.Join(dir, "manual.sql.gz")
	mustBackup(t, os.WriteFile(manual, nil, 0600))
	mustBackup(t, r.trimArchives(dir, now, true))
	if _, err = os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("expired remote archive survived")
	}
	if _, err = os.Stat(recent); err != nil {
		t.Fatal("used peer clock for retention")
	}
	r.Backup.RemoteMaxMB = 1
	mustBackup(t, r.trimArchives(dir, now, true))
	if _, err = os.Stat(recent); !os.IsNotExist(err) {
		t.Fatal("remote size cap ignored")
	}
	a, _ := sampleBackup(t, now.Add(time.Hour))
	p.receiver.Reserve = 1 << 24
	p.transfer(t, a, nil, -1, false)
	if _, err = os.Stat(filepath.Join(dir, a.Key)); !os.IsNotExist(err) {
		t.Fatal("reserve bypassed")
	}
	for _, path := range []string{manual, fresh} {
		_, err = os.Stat(path)
		mustBackup(t, err)
	}
	local, err := s.backupDir()
	mustBackup(t, err)
	expired := add(local, now.Add(-4*24*time.Hour), now)
	add(local, now, now)
	mustBackup(t, s.trimArchives(local, now, false))
	if s.state.h.LastUnconfirmedRemoval != filepath.Base(expired) {
		t.Fatal("silent loss of unconfirmed archive")
	}
}

func TestBackupWorkerRetries(t *testing.T) {
	p := newBackupPair(t, 0)
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	mustBackup(t, err)
	defer ln.Close()
	mustBackup(t, ln.SetDeadline(time.Now().Add(8*time.Second)))
	s := p.sender
	s.TargetHost = "127.0.0.1"
	s.TargetPort = uint16(ln.Addr().(*net.TCPAddr).Port)
	s.Sync.Tool = filepath.Join(s.NodeDir, "test-dump")
	mustBackup(t, os.WriteFile(s.Sync.Tool, []byte("#!/bin/sh\necho 'SELECT 2;'\n"), 0700))
	stopped := make(chan struct{})
	go func() { defer close(stopped); s.pushBackups(p.client) }()
	defer func() { close(s.state.stop); <-stopped }()
	_, err = s.backupCycle()
	mustBackup(t, err)
	first, err := ln.Accept()
	mustBackup(t, err)
	first.Close()
	second, err := ln.Accept()
	mustBackup(t, err)
	c := tls.Server(second, p.server)
	defer c.Close()
	mustBackup(t, p.receiver.receiveBackup(wire{c, 3 * time.Second}))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.state.Lock()
		h := s.state.h
		s.state.Unlock()
		if h.RemoteBackup == "idle" && h.PendingBackups == 0 && h.LastRemoteBackup != "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no confirmation after retry")
}
