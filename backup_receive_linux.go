package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func ownsBackupDir(info os.FileInfo) bool {
	return int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid()
}

func backupHash(h string) bool {
	if len(h) != 64 || strings.ToLower(h) != h {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

// This channel never opens a database or executes the SQL it receives.
func (s settings) receiveBackup(w wire) error {
	offer, err := w.expect("backup")
	if err != nil {
		return err
	}
	a := offer.Archive
	if a == nil || a.GTID != "" || a.Size <= 0 || a.Size > s.Sync.MaxMB<<20 || !backupHash(a.Hash) {
		return errors.New("invalid backup metadata or size")
	}
	if _, ok := archiveTime(a.Key); !ok {
		return errors.New("invalid backup name")
	}
	dir, err := s.backupDir()
	if err != nil {
		return err
	}
	s.state.update(func(h *health) { h.RemoteBackup = "receiving " + a.Key })
	if err = s.storeBackup(w, dir, *a); err != nil {
		return err
	}
	s.state.update(func(h *health) {
		h.RemoteBackup = "stored"
		h.LastRemoteBackup = a.Key
	})
	log.Printf("stored remote backup: %s", a.Key)
	return w.send(message{Kind: "stored", Archive: a})
}

func (s settings) storeBackup(w wire, dir string, a archive) error {
	final := filepath.Join(dir, a.Key)
	if info, err := os.Lstat(final); err == nil {
		// ACK lost after publication. Check the existing copy in place and
		// never replace it or refresh its retention age on a retry.
		if !info.Mode().IsRegular() || info.Size() != a.Size {
			return errors.New("backup name conflict")
		}
		f, err := os.Open(final)
		if err != nil {
			return err
		}
		defer f.Close()
		if err = w.send(message{Kind: "offset", Key: a.Hash, Offset: a.Size}); err != nil {
			return err
		}
		if err = verify(f, a); err != nil {
			return fmt.Errorf("existing backup conflict: %w", err)
		}
		return syncDir(dir)
	} else if !os.IsNotExist(err) {
		return err
	}

	part, err := backupPartial(dir, a)
	if err != nil {
		return err
	}
	defer part.Close()
	offset, err := part.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	n := a.Size - offset
	if err = space(part.Name(), s.Reserve+((n+(1<<20)-1)>>20)); err != nil {
		return err
	}
	if err = w.send(message{Kind: "offset", Key: a.Hash, Offset: offset}); err != nil {
		return err
	}
	// Recheck the reserve while other channels may be writing to this disk.
	for n > 0 {
		chunk := min(n, int64(32<<20))
		if err = copyStream(part, w.Conn, w.Conn, chunk, w.wait, false); err != nil {
			return err
		}
		n -= chunk
		if err = space(part.Name(), s.Reserve+((n+(1<<20)-1)>>20)); err != nil {
			return err
		}
	}
	if err = verify(part, a); err != nil {
		if e := os.Remove(part.Name()); e != nil {
			return errors.Join(err, e)
		}
		return err
	}
	now := time.Now()
	if err = os.Chtimes(part.Name(), now, now); err != nil {
		return err
	}
	if err = part.Sync(); err != nil {
		return err
	}
	if err = part.Close(); err != nil {
		return err
	}
	// Publish without overwriting any existing archive, then durably commit
	// this name before allowing retention to touch previous backups.
	if err = unix.Renameat2(unix.AT_FDCWD, part.Name(), unix.AT_FDCWD, final, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	if err = syncDir(dir); err != nil {
		return err
	}
	if err = s.trimArchives(dir, now, true); err != nil {
		return fmt.Errorf("backup retention: %w", err)
	}
	return nil
}

// The receiver has one backup slot. Keep at most one resumable, content-
// addressed partial file even when the sender expires an unsent archive.
func backupPartial(dir string, a archive) (*os.File, error) {
	const prefix = ".locsync-backup-"
	const suffix = ".part"
	path := filepath.Join(dir, prefix+a.Hash+suffix)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		h, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		h, ok = strings.CutSuffix(h, suffix)
		if !ok || !backupHash(h) || !entry.Type().IsRegular() {
			continue
		}
		if h != a.Hash {
			if err = os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	flags := os.O_RDWR | os.O_CREATE | os.O_EXCL
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return nil, errors.New("expected a private regular backup partial")
		}
		if info.Size() > a.Size {
			if err = os.Remove(path); err != nil {
				return nil, err
			}
		} else {
			flags = os.O_RDWR
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return os.OpenFile(path, flags, 0600)
}
