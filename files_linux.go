package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const staging = ".locsync-partial"

type entry struct {
	Identity    string `json:",omitempty"`
	Path        string
	Hash        string
	Size        int64
	Mode        uint32
	Time        int64
	User, Group string
	Dir         bool
}
type manifest struct {
	delta map[string]bool
	Moves map[string]bool `json:",omitempty"`
	Exclusions
	Root        string
	Destination string
	Entries     []entry
	Delete      bool
}
type request struct {
	Index  int
	Offset int64
}

func writePacket(c *tls.Conn, v any, wait time.Duration) error {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if err := json.NewEncoder(z).Encode(v); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	if buf.Len() > 64<<20 {
		return errors.New("file manifest too large")
	}
	c.SetWriteDeadline(time.Now().Add(wait))
	if err := binary.Write(c, binary.BigEndian, uint32(buf.Len())); err != nil {
		return err
	}
	_, err := io.Copy(c, &buf)
	return err
}
func readPacket(c *tls.Conn, v any, wait time.Duration) error {
	c.SetReadDeadline(time.Now().Add(wait))
	var n uint32
	if err := binary.Read(c, binary.BigEndian, &n); err != nil {
		return err
	}
	if n == 0 || n > 64<<20 {
		return errors.New("invalid file frame")
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(c, p); err != nil {
		return err
	}
	z, err := gzip.NewReader(bytes.NewReader(p))
	if err != nil {
		return err
	}
	defer z.Close()
	return json.NewDecoder(io.LimitReader(z, 256<<20)).Decode(v)
}

func safePath(p string) bool {
	return utf8.ValidString(p) && fs.ValidPath(p) && p != "." && p != staging && !strings.HasPrefix(p, staging+"/") && !strings.ContainsRune(p, 0)
}

type fingerprint struct {
	Device            uint64
	Inode             uint64
	Size, Csec, Cnano int64
}

func stamp(info os.FileInfo) fingerprint {
	st := info.Sys().(*syscall.Stat_t)
	return fingerprint{uint64(st.Dev), st.Ino, info.Size(), int64(st.Ctim.Sec), int64(st.Ctim.Nsec)}
}

type cached struct {
	Stamp fingerprint
	Hash  string
}
type hashes map[string]cached

func (cache hashes) sum(root *os.Root, path string, info os.FileInfo) (string, error) {
	before := stamp(info)
	if hit, ok := cache[path]; ok && hit.Stamp == before {
		return hit.Hash, nil
	}
	f, err := root.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || stamp(st) != before {
		return "", fmt.Errorf("file changed: %s", path)
	}
	hash, err := digest(f)
	if err != nil {
		return "", err
	}
	if st, err := f.Stat(); err != nil || stamp(st) != before {
		return "", fmt.Errorf("file changed: %s", path)
	}
	cache[path] = cached{before, hash}
	return hash, nil
}

// Reinstall watches before walking children. A second pass covers events during a transfer.
func (s settings) scan(fd int, root *os.Root, cache hashes, _ map[int]bool) (manifest, error) {
	return s.scanPaths(fd, root, cache, map[int]string{}, manifest{}, nil)
}
func (s settings) scanPaths(fd int, root *os.Root, cache hashes, watches map[int]string, old manifest, dirty map[string]bool) (manifest, error) {
	m := manifest{Root: s.Files.Root, Delete: s.Files.Delete, Exclusions: s.Files.Exclusions}
	touched := map[int]bool{}
	if dirty != nil {
		for _, e := range old.Entries {
			if !changedPath(e.Path, dirty) {
				m.Entries = append(m.Entries, e)
			}
		}
	}
	users, groups := map[uint32]string{}, map[uint32]string{}
	rules, err := m.Exclusions.compile()
	if err != nil {
		return m, err
	}
	visit := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// A promoted receiver keeps its private transfer staging directory.
		if path == staging && d.IsDir() {
			return fs.SkipDir
		}
		if path != "." && rules.excluded(path, d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if path != "." && !safePath(path) {
			return fmt.Errorf("invalid or reserved name %q", path)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			wd, watchErr := unix.InotifyAddWatch(fd, filepath.Join(s.Files.Root, path), unix.IN_ONLYDIR|unix.IN_DONT_FOLLOW|unix.IN_CREATE|unix.IN_DELETE|unix.IN_MOVED_FROM|unix.IN_MOVED_TO|unix.IN_ATTRIB|unix.IN_CLOSE_WRITE|unix.IN_MOVE_SELF|unix.IN_DELETE_SELF)
			if watchErr != nil {
				return watchErr
			}
			watches[wd] = path
			touched[wd] = true
			if path == "." {
				return nil
			}
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("symlink or special file refused: %s", path)
		}
		st := info.Sys().(*syscall.Stat_t)
		if _, ok := users[st.Uid]; !ok {
			u, err := user.LookupId(strconv.Itoa(int(st.Uid)))
			if err != nil {
				return err
			}
			users[st.Uid] = u.Username
		}
		if _, ok := groups[st.Gid]; !ok {
			g, err := user.LookupGroupId(strconv.Itoa(int(st.Gid)))
			if err != nil {
				return err
			}
			groups[st.Gid] = g.Name
		}
		e := entry{Path: path, Mode: uint32(info.Mode().Perm()), Time: info.ModTime().UnixNano(), Dir: info.IsDir(), User: users[st.Uid], Group: groups[st.Gid]}
		e.Identity = sourceIdentity(filepath.Join(s.Files.Root, path), st)
		if !e.Dir {
			e.Size = info.Size()
			e.Hash, err = cache.sum(root, path, info)
			if err != nil {
				return err
			}
		}
		m.Entries = append(m.Entries, e)
		return nil
	}
	if dirty == nil {
		err = fs.WalkDir(root.FS(), ".", visit)
	} else {
		for path := range dirty {
			if changedPath(filepath.Dir(path), dirty) {
				continue
			}
			if _, e := root.Lstat(path); os.IsNotExist(e) {
				delete(cache, path)
				continue
			}
			if err = fs.WalkDir(root.FS(), path, visit); err != nil {
				break
			}
		}
	}
	sort.Slice(m.Entries, func(i, j int) bool { return m.Entries[i].Path < m.Entries[j].Path })
	if err == nil {
		for wd, current := range watches {
			if !touched[wd] && (dirty == nil || changedPath(current, dirty)) {
				_, _ = unix.InotifyRmWatch(fd, uint32(wd))
				delete(watches, wd)
			}
		}
	}
	return m, err
}

func (s settings) watchFiles(cfg *tls.Config) {
	for {
		err := s.watchSession(cfg)
		s.state.update(func(h *health) { h.Files = fmt.Sprint(err) })
		log.Printf("file watch: %v; retrying", err)
		time.Sleep(time.Duration(s.Sync.Retry) * time.Second)
	}
}
func (s settings) watchSession(cfg *tls.Config) error {
	root, err := os.OpenRoot(s.Files.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	original, err := root.Stat(".")
	if err != nil {
		return err
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	cache := hashes{}
	watches := map[int]string{}
	var old manifest
	var dirty map[string]bool
	deadline := time.Now().Add(time.Duration(s.Files.Rescan) * time.Second)
	for {
		info, err := os.Stat(s.Files.Root)
		if err != nil || !os.SameFile(original, info) {
			return errors.New("source directory changed")
		}
		if err = s.guardRoot(original); err != nil {
			return err
		}
		m, err := s.scanPaths(fd, root, cache, watches, old, dirty)
		if err != nil {
			return err
		}
		if info, err = os.Stat(s.Files.Root); err != nil || !os.SameFile(original, info) {
			return errors.New("source directory changed during scan")
		}
		if err = s.pushTree(cfg, root, m, dirty != nil); err != nil {
			return err
		}
		old = m
		dirty, err = readChanges(fd, watches, deadline, time.Duration(s.Files.Debounce)*time.Millisecond)
		if err != nil {
			return err
		}
		if dirty == nil {
			cache = hashes{}
			deadline = time.Now().Add(time.Duration(s.Files.Rescan) * time.Second)
		}
	}
}
func (s settings) sendFiles(cfg *tls.Config, root *os.Root, m manifest) error {
	return s.pushTree(cfg, root, m, false)
}
func (s settings) pushTree(cfg *tls.Config, root *os.Root, m manifest, delta bool) error {
	prev, err := s.ledger()
	if err != nil {
		return err
	}
	m = s.visible(m, prev)

	d := net.Dialer{Timeout: s.timeout(), LocalAddr: &net.TCPAddr{Port: int(s.Files.SourcePort)}}
	raw, err := d.Dial("tcp", s.address())
	if err != nil {
		return err
	}
	c := tls.Client(raw, cfg)
	defer c.Close()
	wait := s.timeout()
	c.SetDeadline(time.Now().Add(wait))
	if err = c.Handshake(); err != nil {
		return err
	}
	if err = sendInventory(c, m, prev, delta, s.Generation, wait); err != nil {
		return err
	}
	// Inventory comparison and fsync can take longer than a single socket operation.
	batchWait := wait
	if s.Sync != nil {
		batchWait = max(wait, time.Duration(s.Sync.IOTimeout)*time.Second)
	}
	var need []request
	if err = readPacket(c, &need, batchWait); err != nil {
		return err
	}
	log.Printf("files: %d entries, %d requested", len(m.Entries), len(need))
	var sent int64
	seen := map[int]bool{}
	for _, q := range need {
		if q.Index < 0 || q.Index >= len(m.Entries) || seen[q.Index] {
			return errors.New("invalid file index")
		}
		seen[q.Index] = true
		e := m.Entries[q.Index]
		if e.Dir || q.Offset < 0 || q.Offset > e.Size {
			return errors.New("invalid file offset")
		}
		f, err := root.OpenFile(e.Path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() != e.Size || st.ModTime().UnixNano() != e.Time {
			f.Close()
			return fmt.Errorf("file changed: %s", e.Path)
		}
		if e.Size > 32<<20 {
			log.Printf("files: uploading %s from %d/%d", e.Path, q.Offset, e.Size)
		}
		c.SetWriteDeadline(time.Now().Add(wait))
		if err = binary.Write(c, binary.BigEndian, uint32(q.Index)); err != nil {
			f.Close()
			return err
		}
		_, err = f.Seek(q.Offset, 0)
		if err == nil {
			err = copyStream(c, f, c, e.Size-q.Offset, wait, true)
		}
		f.Close()
		if err != nil {
			return err
		}
		sent += e.Size - q.Offset
	}
	// A zero-byte file has no payload. Explicit completion distinguishes
	// a successful transfer from a sender that could no longer open its path.
	if err = writePacket(c, "publish", wait); err != nil {
		return err
	}
	var ack string
	if err = readPacket(c, &ack, batchWait); err != nil {
		return err
	}
	if ack != "committed" {
		return errors.New("missing file ACK")
	}
	if err = s.saveLedger(m, prev, true); err != nil {
		return err
	}
	s.state.files(len(m.Entries))
	log.Printf("files: committed %d entries, %d bytes sent", len(m.Entries), sent)
	return nil
}

func copyStream(dst io.Writer, src io.Reader, c *tls.Conn, n int64, wait time.Duration, sending bool) error {
	for n > 0 {
		if sending {
			c.SetWriteDeadline(time.Now().Add(wait))
		} else {
			c.SetReadDeadline(time.Now().Add(wait))
		}
		size := min(n, int64(1<<20))
		if _, err := io.CopyN(dst, src, size); err != nil {
			return err
		}
		n -= size
	}
	return nil
}

type owners struct{ users, groups map[string]int }

func (o owners) ids(e entry) (int, int, error) {
	uid, ok := o.users[e.User]
	if !ok {
		u, err := user.Lookup(e.User)
		if err != nil {
			return 0, 0, err
		}
		uid, err = strconv.Atoi(u.Uid)
		if err != nil {
			return 0, 0, err
		}
		o.users[e.User] = uid
	}
	gid, ok := o.groups[e.Group]
	if !ok {
		g, err := user.LookupGroup(e.Group)
		if err != nil {
			return 0, 0, err
		}
		gid, err = strconv.Atoi(g.Gid)
		if err != nil {
			return 0, 0, err
		}
		o.groups[e.Group] = gid
	}
	return uid, gid, nil
}
func partName(e entry) string {
	return fmt.Sprintf("%s/%x", staging, sha256.Sum256([]byte(e.Path+"\x00"+e.Hash)))
}

func directory(root *os.Root, path string, mode os.FileMode, uid, gid int) error {
	if err := root.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if info, err := root.Lstat(path); err != nil || !info.IsDir() {
		return fmt.Errorf("unsafe destination directory: %s", path)
	}
	f, err := root.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	stat := st.Sys().(*syscall.Stat_t)
	if path == staging && (int(stat.Uid) != os.Geteuid() || st.Mode().Perm() != 0700) {
		return errors.New("unsafe staging directory")
	}
	if int(stat.Uid) != uid || int(stat.Gid) != gid {
		if err = f.Chown(uid, gid); err != nil {
			return err
		}
	}
	if st.Mode().Perm() != mode {
		return f.Chmod(mode)
	}
	return nil
}

func stageOne(stage *os.File, e entry, off int64, c *tls.Conn, wait time.Duration) error {
	path := filepath.Base(partName(e))
	dirFD := int(stage.Fd())
	fd, err := unix.Openat(dirFD, path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != off || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("unsafe partial file")
	}
	h := sha256.New()
	if _, err = io.CopyN(h, f, off); err != nil {
		return err
	}
	if err = copyStream(io.MultiWriter(f, h), c, c, e.Size-off, wait, false); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != e.Hash {
		_ = unix.Unlinkat(dirFD, path, 0)
		return fmt.Errorf("content mismatch: %s", e.Path)
	}
	return f.Sync()
}
func publishOne(root *os.Root, stage *os.File, e entry, o owners) error {
	path := filepath.Base(partName(e))
	dirFD := int(stage.Fd())
	fd, err := unix.Openat(dirFD, path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != e.Size || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("invalid staged file")
	}
	uid, gid, err := o.ids(e)
	if err != nil {
		return err
	}
	if err = f.Chown(uid, gid); err != nil {
		return err
	}
	if err = f.Chmod(os.FileMode(e.Mode)); err != nil {
		return err
	}
	t := unix.NsecToTimespec(e.Time)
	if err = unix.UtimesNanoAt(dirFD, path, []unix.Timespec{t, t}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	parent, err := root.OpenFile(filepath.Dir(e.Path), os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err = unix.Renameat(dirFD, path, int(parent.Fd()), filepath.Base(e.Path)); err != nil {
		return err
	}
	return parent.Sync()
}

// Access serialized by the receiver's single file-session slot. File hashes are
// reused only while the inode, size and ctime match. Periodic rescans force rehash.
type fileReceiver struct {
	cache   hashes
	expires time.Time
}

func (s settings) receiveFiles(c *tls.Conn, state *fileReceiver) error {
	wait := s.timeout()
	ledger, err := s.ledger()
	if err != nil {
		return err
	}
	m, err := receiveInventory(c, ledger, s.Generation, wait)
	if err != nil {
		return err
	}
	previous := ledger.Tree
	reversing := ledger.Sent && ledger.Generation < s.Generation
	if previous.Root != "" && !reversing && (previous.Root != m.Root || previous.Destination != "" && previous.Destination != s.Files.Root) {
		return errors.New("different file source")
	}
	rules, err := m.Exclusions.compile()
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(s.Files.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	stRoot, err := root.Stat(".")
	if err != nil {
		return err
	}
	if err = s.guardRoot(stRoot); err != nil {
		return err
	}
	if err = directory(root, staging, 0700, os.Geteuid(), os.Getegid()); err != nil {
		return err
	}
	stage, err := root.OpenFile(staging, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer stage.Close()
	si, err := stage.Stat()
	if err != nil || int(si.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || si.Mode().Perm() != 0700 {
		return errors.New("staging directory replaced")
	}

	if time.Now().After(state.expires) {
		state.cache = hashes{}
		state.expires = time.Now().Add(time.Duration(s.Files.Rescan) * time.Second)
	}
	cache := state.cache
	o := owners{map[string]int{}, map[string]int{}}
	current := map[string]bool{".": true}
	renamed := renameSources(previous, m)
	if reversing {
		renamed = m.Moves
	}
	var conflicts []string
	blocked := map[string]bool{}
	if reversing {
		if err = s.checkReverse(root, previous, m, cache); err != nil {
			return err
		}
	}
	var need []request
	for i, e := range m.Entries {
		if !safePath(e.Path) || rules.excluded(e.Path, e.Dir) || current[e.Path] || !current[filepath.Dir(e.Path)] || e.Mode > 0777 || e.Size < 0 {
			return fmt.Errorf("invalid manifest path %q", e.Path)
		}
		current[e.Path] = true
		if blocked[filepath.Dir(e.Path)] {
			blocked[e.Path] = true
			continue
		}
		uid, gid, err := o.ids(e)
		if err != nil {
			return err
		}
		if m.delta != nil && !m.delta[e.Path] {
			continue
		}
		if e.Dir {
			if info, err := root.Lstat(e.Path); err == nil && !info.IsDir() {
				conflicts = append(conflicts, e.Path)
				blocked[e.Path] = true
				continue
			} else if err != nil && !os.IsNotExist(err) {
				return err
			}
			continue
		}
		if len(e.Hash) != 64 {
			return errors.New("invalid file hash")
		}
		info, err := root.Lstat(e.Path)
		if err == nil {
			if !info.Mode().IsRegular() {
				conflicts = append(conflicts, e.Path)
				blocked[e.Path] = true
				continue
			}
			st := info.Sys().(*syscall.Stat_t)
			if info.Size() == e.Size && info.Mode().Perm() == os.FileMode(e.Mode) && int(st.Uid) == uid && int(st.Gid) == gid {
				h, err := cache.sum(root, e.Path, info)
				if err != nil {
					return err
				}
				if h == e.Hash {
					continue
				}
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		var off int64
		if p, err := root.Lstat(partName(e)); err == nil {
			off = p.Size()
			if !p.Mode().IsRegular() || off > e.Size {
				return errors.New("bad partial file")
			}
		}
		need = append(need, request{i, off})
	}
	if err = s.deleteGuard(previous, m, current, renamed, rules); err != nil {
		return err
	}
	var needed int64
	for _, q := range need {
		needed += m.Entries[q.Index].Size - q.Offset
	}
	if err = space(filepath.Join(s.Files.Root, staging), s.Reserve+(needed>>20)); err != nil {
		return err
	}
	sort.SliceStable(need, func(i, j int) bool { return m.Entries[need[i].Index].Size < m.Entries[need[j].Index].Size })
	if err = writePacket(c, need, wait); err != nil {
		return err
	}
	for _, q := range need {
		e := m.Entries[q.Index]
		var index uint32
		c.SetReadDeadline(time.Now().Add(wait))
		if err = binary.Read(c, binary.BigEndian, &index); err != nil {
			return err
		}
		if int(index) != q.Index {
			return errors.New("unexpected file index")
		}
		if err = stageOne(stage, e, q.Offset, c, wait); err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
	}
	var commit string
	if err = readPacket(c, &commit, wait); err != nil {
		return err
	}
	if now, err := os.Stat(s.Files.Root); err != nil || !os.SameFile(stRoot, now) {
		return errors.New("destination root replaced during transfer")
	}
	if commit != "publish" {
		return errors.New("missing file commit")
	}
	for _, e := range m.Entries {
		if !e.Dir || blocked[e.Path] || m.delta != nil && !m.delta[e.Path] {
			continue
		}
		uid, gid, err := o.ids(e)
		if err != nil {
			return err
		}
		if err = directory(root, e.Path, os.FileMode(e.Mode), uid, gid); err != nil {
			return err
		}
	}
	for _, q := range need {
		if err = publishOne(root, stage, m.Entries[q.Index], o); err != nil {
			return err
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("destination type conflict (%d): %s; other files published", len(conflicts), conflicts[0])
	}
	for path := range cache {
		if !current[path] {
			delete(cache, path)
		}
	}
	mirrorDeletes := m.Delete && s.Files.Delete
	if mirrorDeletes || len(renamed) > 0 {
		for i := len(previous.Entries) - 1; i >= 0; i-- {
			e := previous.Entries[i]
			if current[e.Path] || !safePath(e.Path) || rules.excluded(e.Path, e.Dir) || (!mirrorDeletes && !renamed[e.Path]) {
				continue
			}
			info, err := root.Lstat(e.Path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			uid, gid, err := o.ids(e)
			if err != nil {
				continue
			}
			st := info.Sys().(*syscall.Stat_t)
			if int(st.Uid) != uid || int(st.Gid) != gid || uint32(info.Mode().Perm()) != e.Mode {
				continue
			}
			if !e.Dir {
				if !info.Mode().IsRegular() || info.Size() != e.Size {
					continue
				}
				h, err := cache.sum(root, e.Path, info)
				if err != nil {
					return err
				}
				if h != e.Hash {
					log.Printf("files: preserved locally changed %s", e.Path)
					continue
				}
			} else if !info.IsDir() {
				continue
			}
			if latest, err := root.Lstat(e.Path); err != nil || stamp(latest) != stamp(info) {
				continue
			}
			if err = root.Remove(e.Path); err != nil && !errors.Is(err, unix.ENOTEMPTY) {
				return err
			}
		}
	}
	m.Destination = s.Files.Root
	if err = s.saveLedger(m, ledger, false); err != nil {
		return err
	}
	s.state.files(len(m.Entries))
	log.Printf("files: committed %d entries, received %d files", len(m.Entries), len(need))
	return writePacket(c, "committed", wait)
}
