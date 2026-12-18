package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func changedPath(p string, dirty map[string]bool) bool {
	for p != "." && p != "/" {
		if dirty[p] {
			return true
		}
		p = filepath.Dir(p)
	}
	return false
}
func readChanges(fd int, watches map[int]string, deadline time.Time, debounce time.Duration) (map[string]bool, error) {
	buf := make([]byte, 128<<10)
	changes := map[string]bool{}
	for {
		wait := time.Until(deadline)
		if wait <= 0 {
			return nil, nil
		}
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, int(wait.Milliseconds())+1)
		if err == unix.EINTR {
			continue
		}
		if err != nil || n == 0 {
			return nil, err
		}
		time.Sleep(debounce)
		for {
			size, err := unix.Read(fd, buf)
			if err == unix.EAGAIN {
				break
			}
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return nil, err
			}
			for p := 0; p < size; {
				data := buf[p:size]
				if len(data) < 16 {
					return nil, errors.New("short inotify record")
				}
				wd := int(binary.NativeEndian.Uint32(data))
				mask := binary.NativeEndian.Uint32(data[4:])
				length := int(binary.NativeEndian.Uint32(data[12:]))
				p += 16 + length
				if mask&unix.IN_Q_OVERFLOW != 0 || p > size {
					return nil, nil
				}
				parent, ok := watches[wd]
				if mask&unix.IN_IGNORED != 0 {
					if ok {
						return nil, nil
					}
					continue
				}
				if !ok || length == 0 {
					return nil, nil
				}
				path := filepath.Join(parent, string(bytes.TrimRight(data[16:16+length], "\x00")))
				if path != staging {
					changes[path] = true
				}
				if len(changes) > 8192 {
					return nil, nil
				}
			}
		}
		if len(changes) > 0 {
			return changes, nil
		}
	}
}

func (s settings) guardRoot(st os.FileInfo) error {
	if s.NodeDir == "" {
		return nil
	}
	if err := s.isolate(s.configPath); err != nil {
		return err
	}
	path := filepath.Join(s.NodeDir, "file-root.json")
	stat := st.Sys().(*syscall.Stat_t)
	identity := fmt.Sprintf("%s:%d:%d:%s", s.Files.Root, stat.Dev, stat.Ino, sourceIdentity(s.Files.Root, stat))
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
	var old string
	err := readJSON(path, &old)
	if err == nil && old == id {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if old != "" && s.Files.RootID != id {
		return fmt.Errorf("file root replaced; inspect mount, approve_root=%s", id)
	}
	return writeJSON(path, id)
}

type inventory struct {
	Tree       manifest
	Generation uint64
	Sent       bool
	Local      map[string]string
	Retired    map[string]entry
}

func (s settings) ledger() (inventory, error) {
	var h inventory
	if s.NodeDir == "" {
		return h, nil
	}
	err := readJSON(filepath.Join(s.NodeDir, "inventory.json"), &h)
	if os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(s.NodeDir, "inventory-required.json")); !os.IsNotExist(err) {
			return h, errors.New("confirmed inventory missing; inspect node state")
		}
		name := "managed-files.json"
		if s.Generation != 0 {
			name = fmt.Sprintf("managed-files-%d.json", s.Generation)
			h.Generation = s.Generation
		}
		err = readJSON(filepath.Join(s.NodeDir, name), &h.Tree)
		if os.IsNotExist(err) && s.Generation != 0 {
			// v0.1 senders did not store their manifests. Bootstrap only on an
			// explicit legacy upgrade, never after loss of a confirmed inventory.
			if s.Role != "sender" {
				return h, errors.New("missing confirmed inventory for handover")
			}
		}
		if os.IsNotExist(err) {
			err = nil
		}
	}
	if h.Generation > s.Generation {
		return h, errors.New("stale file generation")
	}
	return h, err
}
func sameFile(a, b entry) bool {
	return a.Path == b.Path && a.Hash == b.Hash && a.Dir == b.Dir && a.User == b.User && a.Group == b.Group && a.Mode == b.Mode
}
func byPath(entries []entry) map[string]entry {
	m := make(map[string]entry, len(entries))
	for _, e := range entries {
		m[e.Path] = e
	}
	return m
}
func (s settings) visible(m manifest, h inventory) manifest {
	filtered := make([]entry, 0, len(m.Entries))
	parents := map[string]bool{}
	for _, e := range m.Entries {
		if !sameFile(e, h.Retired[e.Path]) {
			for p := filepath.Dir(e.Path); p != "." && p != "/"; p = filepath.Dir(p) {
				parents[p] = true
			}
		}
	}
	for _, e := range m.Entries {
		if old, ok := h.Retired[e.Path]; ok && sameFile(e, old) && !parents[e.Path] {
			continue
		}
		filtered = append(filtered, e)
	}
	m.Entries = filtered
	if !h.Sent && s.Generation > h.Generation {
		local := make([]entry, 0, len(h.Tree.Entries))
		for _, e := range h.Tree.Entries {
			e.Identity = h.Local[e.Path]
			local = append(local, e)
		}
		m.Moves = renameSources(manifest{Entries: local}, m)
	}
	return m
}
func (s settings) saveLedger(m manifest, prev inventory, sent bool) error {
	if s.NodeDir == "" {
		return nil
	}
	h := inventory{Tree: m, Sent: sent, Generation: s.Generation, Retired: prev.Retired}
	if h.Retired == nil {
		h.Retired = map[string]entry{}
	}
	if !sent {
		h.Local = map[string]string{}
		for _, e := range prev.Tree.Entries {
			h.Retired[e.Path] = e
		}
		for _, e := range m.Entries {
			if m.delta != nil && !m.delta[e.Path] {
				h.Local[e.Path] = prev.Local[e.Path]
				continue
			}
			p := filepath.Join(s.Files.Root, e.Path)
			info, err := os.Lstat(p)
			if err != nil {
				return err
			}
			h.Local[e.Path] = sourceIdentity(p, info.Sys().(*syscall.Stat_t))
		}
	}
	for _, e := range m.Entries {
		delete(h.Retired, e.Path)
	}
	for path := range h.Retired {
		if _, err := os.Lstat(filepath.Join(s.Files.Root, path)); os.IsNotExist(err) {
			delete(h.Retired, path)
		}
	}
	if err := writeJSON(filepath.Join(s.NodeDir, "inventory.json"), h); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(s.NodeDir, "inventory-required.json")); os.IsNotExist(err) {
		return writeJSON(filepath.Join(s.NodeDir, "inventory-required.json"), "v2")
	}
	return nil
}
func treeID(m manifest) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, e := range m.Entries {
		_ = enc.Encode(e)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Each chunk carries only changed entries or explicit removals, never an implicit truncation.
type page struct {
	Header            *manifest
	Base, Hash, Prior string
	Entries           []entry
	Removed           []string
	Last              bool
}

func sendInventory(c *tls.Conn, m manifest, h inventory, delta bool, g uint64, wait time.Duration) error {
	meta := m
	meta.Entries = nil
	p := page{Header: &meta, Hash: treeID(m)}
	if g > h.Generation {
		p.Prior = treeID(h.Tree)
	}
	var old map[string]entry
	if delta && h.Sent && h.Generation == g {
		p.Base = treeID(h.Tree)
		old = byPath(h.Tree.Entries)
	}
	flush := func() error {
		if len(p.Entries)+len(p.Removed) < 2048 {
			return nil
		}
		err := writePacket(c, p, wait)
		p = page{}
		return err
	}
	for _, e := range m.Entries {
		prev := old[e.Path]
		delete(old, e.Path)
		if prev == e {
			continue
		}
		p.Entries = append(p.Entries, e)
		if err := flush(); err != nil {
			return err
		}
	}
	for path := range old {
		p.Removed = append(p.Removed, path)
		if err := flush(); err != nil {
			return err
		}
	}
	p.Last = true
	return writePacket(c, p, wait)
}
func receiveInventory(c *tls.Conn, h inventory, g uint64, wait time.Duration) (manifest, error) {
	var m manifest
	var hash string
	tree := map[string]entry{}
	for i := 0; ; i++ {
		var p page
		if err := readPacket(c, &p, wait); err != nil {
			return m, err
		}
		if i == 0 {
			if p.Header == nil || len(p.Header.Entries) != 0 {
				return m, errors.New("missing inventory header")
			}
			if h.Sent && g > h.Generation && p.Prior != treeID(h.Tree) {
				return m, errors.New("missing common file checkpoint")
			}
			m = *p.Header
			hash = p.Hash
			if p.Base != "" {
				if g != h.Generation || p.Base != treeID(h.Tree) {
					return m, errors.New("inventory base mismatch; retry full scan")
				}
				tree = byPath(h.Tree.Entries)
				m.delta = map[string]bool{}
			}
		}
		for _, e := range p.Entries {
			tree[e.Path] = e
			if m.delta != nil {
				m.delta[e.Path] = true
			}
		}
		for _, path := range p.Removed {
			delete(tree, path)
		}
		if p.Last {
			break
		}
	}
	for _, e := range tree {
		m.Entries = append(m.Entries, e)
	}
	sort.Slice(m.Entries, func(i, j int) bool { return m.Entries[i].Path < m.Entries[j].Path })
	if treeID(m) != hash {
		return m, errors.New("inventory digest mismatch")
	}
	return m, nil
}
func (s settings) deleteGuard(old, m manifest, current, renamed map[string]bool, rules exclusionRules) error {
	var gone []string
	for _, e := range old.Entries {
		if !current[e.Path] && !rules.excluded(e.Path, e.Dir) && (m.Delete && s.Files.Delete || renamed[e.Path]) {
			gone = append(gone, e.Path)
		}
	}
	n, total := len(gone), len(old.Entries)
	if n == 0 {
		return nil
	}
	if len(m.Entries) == 0 || s.Files.MaxDelete > 0 && n > s.Files.MaxDelete || total >= 10 && s.Files.Percent > 0 && n*100 > total*s.Files.Percent {
		token := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(s.Generation, treeID(old), treeID(m)))))
		if token != s.Files.Approve {
			return fmt.Errorf("paused deletion of %d/%d entries; check root, approve_deletions=%s", n, total, token)
		}
	}
	return nil
}
func (s settings) checkReverse(root *os.Root, old, m manifest, cache hashes) error {
	want := byPath(m.Entries)
	for _, e := range old.Entries {
		st, err := root.Lstat(e.Path)
		if os.IsNotExist(err) && want[e.Path].Path == "" {
			continue
		}
		if err != nil {
			return fmt.Errorf("reverse conflict %s: %w", e.Path, err)
		}
		if st.IsDir() != e.Dir {
			return fmt.Errorf("reverse type conflict: %s", e.Path)
		}
		if !e.Dir {
			hash, err := cache.sum(root, e.Path, st)
			if err != nil {
				return err
			}
			if hash != e.Hash && hash != want[e.Path].Hash {
				return fmt.Errorf("reverse content conflict: %s", e.Path)
			}
		}
	}
	return nil
}
func (s settings) checkScope() error {
	if s.Files == nil {
		return nil
	}
	h, err := s.ledger()
	if err != nil {
		return err
	}
	if h.Tree.Delete != s.Files.Delete || !sameScope(h.Tree.Exclusions, s.Files.Exclusions) {
		return errors.New("reverse exclusions or deletion policy differ")
	}
	return nil
}
func (s settings) fileProof(freeze bool) (string, error) {
	if s.Files == nil {
		return "", nil
	}
	h, err := s.ledger()
	if err != nil {
		return "", err
	}
	if h.Tree.Root == "" || h.Generation != s.Generation || h.Sent != (s.Role == "sender") {
		return "", errors.New("file batch not yet confirmed")
	}
	f := *s.Files
	if !h.Sent {
		f.Exclusions = h.Tree.Exclusions
	}
	s.Files = &f
	root, err := os.OpenRoot(f.Root)
	if err != nil {
		return "", err
	}
	defer root.Close()
	st, err := root.Stat(".")
	if err != nil {
		return "", err
	}
	if err = s.guardRoot(st); err != nil {
		return "", err
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return "", err
	}
	defer unix.Close(fd)
	tree, err := s.scan(fd, root, hashes{}, nil)
	if err != nil {
		return "", err
	}
	present := byPath(s.visible(tree, h).Entries)
	for _, e := range h.Tree.Entries {
		if !sameFile(e, present[e.Path]) {
			return "", fmt.Errorf("file differs from last commit: %s", e.Path)
		}
		delete(present, e.Path)
	}
	if h.Sent && len(present) != 0 {
		return "", errors.New("unconfirmed file changes")
	}
	if !h.Sent && freeze {
		if h.Retired == nil {
			h.Retired = map[string]entry{}
		}
		for p, e := range present {
			h.Retired[p] = e
		}
		if err = writeJSON(filepath.Join(s.NodeDir, "inventory.json"), h); err != nil {
			return "", err
		}
	}
	return treeID(h.Tree), nil
}
