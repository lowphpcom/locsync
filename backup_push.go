package main

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
)

const backupProtocol = "locsync/backups/1"
const receiptBucket = "backup-receipts"

// A receipt belongs to the pinned peer and an immutable local archive.
// Keep it across generation changes and TLS leaf renewals.
func (s settings) receipt(f backupFile) []byte {
	return []byte(fmt.Sprintf("%x:%d:%d", s.backupPeer, f.Size(), f.ModTime().UnixNano()))
}

func (s settings) pendingBackups(dir string) ([]backupFile, error) {
	files, err := listBackups(dir)
	if err != nil {
		return nil, err
	}
	var pending []backupFile
	err = s.out.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(receiptBucket))
		for _, f := range files {
			if b == nil || !bytes.Equal(b.Get([]byte(f.Name())), s.receipt(f)) {
				pending = append(pending, f)
			}
		}
		return nil
	})
	return pending, err
}

func (s settings) confirmBackup(f backupFile) error {
	return s.out.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(receiptBucket))
		if err != nil {
			return err
		}
		return b.Put([]byte(f.Name()), s.receipt(f))
	})
}

func (s settings) forgetBackup(f backupFile) error {
	var confirmed bool
	err := s.out.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(receiptBucket))
		if b == nil {
			return nil
		}
		key := []byte(f.Name())
		confirmed = bytes.Equal(b.Get(key), s.receipt(f))
		return b.Delete(key)
	})
	if s.remoteBackups() && !confirmed {
		log.Printf("local retention removed backup without remote confirmation: %s", f.Name())
		s.state.update(func(h *health) { h.LastUnconfirmedRemoval = f.Name() })
	}
	return err
}

func (m *monitor) remoteFailure(err error) {
	log.Printf("remote backup failed: %v", err)
	m.update(func(h *health) { h.RemoteBackup = "failed: " + err.Error() })
}

// A completed archive is the queue entry. A wakeup may be coalesced or lost
// on shutdown because every start enumerates all retained local archives.
func (s settings) pushBackups(cfg *tls.Config) {
	var last backupDigest
	for {
		var retry <-chan time.Time
		if err := s.pushPending(cfg, &last); err != nil {
			s.state.remoteFailure(err)
			retry = time.After(time.Duration(s.Sync.Retry) * time.Second)
		}
		select {
		case <-s.state.stop:
			return
		case <-s.backupWake:
		case <-retry:
		}
	}
}

func (s settings) pushPending(cfg *tls.Config, last *backupDigest) error {
	dir, err := s.backupDir()
	if err != nil {
		return err
	}
	pending, err := s.pendingBackups(dir)
	if err != nil {
		return err
	}
	s.state.update(func(h *health) { h.PendingBackups = len(pending) })
	var failed error
	for _, f := range pending {
		s.state.update(func(h *health) { h.RemoteBackup = "sending " + f.Name() })
		if err := s.sendBackup(cfg, dir, f, last); err != nil {
			failed = fmt.Errorf("%s: %w", f.Name(), err)
			// Preserve a partial transfer on connection loss. A rejected
			// archive or an unreadable local file should not stop later ones.
			var netErr net.Error
			if errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return failed
			}
			continue
		}
		if err := s.confirmBackup(f); err != nil {
			return err
		}
		s.state.update(func(h *health) {
			h.PendingBackups--
			h.LastRemoteBackup = f.Name()
		})
		log.Printf("remote backup confirmed: %s", f.Name())
	}
	if failed == nil {
		s.state.update(func(h *health) { h.RemoteBackup = "idle" })
	}
	return failed
}

// Avoid rereading a large immutable dump every retry while the link is down.
type backupDigest struct {
	file os.FileInfo
	hash string
}

func sameBackup(a, b os.FileInfo) bool {
	return a != nil && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

func (s settings) sendBackup(cfg *tls.Config, dir string, item backupFile, last *backupDigest) error {
	f, err := os.Open(filepath.Join(dir, item.Name()))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !sameBackup(item.FileInfo, info) || info.Size() <= 0 || info.Size() > s.Sync.MaxMB<<20 {
		return errors.New("local backup changed or exceeds max_snapshot_mb")
	}
	if !sameBackup(last.file, info) {
		hash, err := digest(f)
		if err != nil {
			return err
		}
		*last = backupDigest{info, hash}
	}
	a := archive{Key: item.Name(), Hash: last.hash, Size: item.Size()}
	d := net.Dialer{Timeout: s.timeout(), LocalAddr: &net.TCPAddr{Port: int(s.Backup.SourcePort)}}
	raw, err := d.Dial("tcp", s.address())
	if err != nil {
		return err
	}
	c := tls.Client(raw, cfg)
	defer c.Close()
	c.SetDeadline(time.Now().Add(s.timeout()))
	if err = c.Handshake(); err != nil {
		return err
	}
	w := wire{c, s.timeout()}
	if err = w.send(message{Kind: "backup", Archive: &a}); err != nil {
		return err
	}
	offset, err := w.expect("offset")
	if err != nil {
		return err
	}
	if offset.Offset < 0 || offset.Offset > a.Size || offset.Key != a.Hash {
		return errors.New("invalid backup resume offset")
	}
	n := a.Size - offset.Offset
	if err = copyStream(c, io.NewSectionReader(f, offset.Offset, n), c, n, s.timeout(), true); err != nil {
		return err
	}
	w.wait = time.Duration(s.Sync.SnapshotTimeout) * time.Second
	ack, err := w.expect("stored")
	if err != nil {
		return err
	}
	if ack.Archive == nil || *ack.Archive != a {
		return errors.New("wrong backup acknowledgement")
	}
	return nil
}
