package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
)

func TestQueueRestartLostAck(t *testing.T) {
	s := settings{NodeDir: t.TempDir(), localIdentity: []byte("first"), Sync: &syncConfig{Include: selection{}, TxMB: 1, QueueMB: 8}}
	q, err := s.openSpool()
	if err != nil {
		t.Fatal(err)
	}
	s.out = q
	initial := "0-1-2,2-2-3"
	if err = q.confirm(initial); err != nil {
		t.Fatal(err)
	}
	pos, _ := mysql.ParseMariadbGTIDSet(initial)
	for _, gtid := range []string{"0-1-3", "2-2-4", "0-1-4"} {
		if err = s.enqueue(pos, batch{GTID: gtid}); err != nil {
			t.Fatal(err)
		}
	}
	q.db.Close()
	s.localIdentity = []byte("different")
	if q, err = s.openSpool(); err == nil {
		q.db.Close()
		t.Fatal("discarded foreign queue")
	}
	s.localIdentity = []byte("first")
	q, err = s.openSpool()
	if err != nil {
		t.Fatal(err)
	}
	defer q.db.Close()
	if q.confirm("0-1-4,2-2-3") == nil {
		t.Fatal("accepted non-prefix position")
	}
	mark, err := q.mark()
	if err != nil || mark.Count != 3 || mark.Base != initial {
		t.Fatal(mark, err)
	}
	if err = q.confirm("2-2-4,0-1-3"); err != nil {
		t.Fatal(err)
	}
	mark, _ = q.mark()
	if mark.Count != 1 || mark.Bytes <= 0 {
		t.Fatal(mark)
	}
	if err = q.confirm(pos.String()); err != nil {
		t.Fatal(err)
	}
	mark, _ = q.mark()
	if mark.Count != 0 || mark.Bytes != 0 || mark.Read != mark.Base {
		t.Fatal(mark)
	}
}
func TestRootAndDeletionApproval(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	s := settings{NodeDir: t.TempDir(), Files: &fileConfig{Root: root, Delete: true, MaxDelete: 1, Percent: 50}}
	st, _ := os.Stat(root)
	if err := s.guardRoot(st); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, root+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	st, _ = os.Stat(root)
	err := s.guardRoot(st)
	if err == nil || !strings.Contains(err.Error(), "approve_root=") {
		t.Fatal(err)
	}
	s.Files.RootID = strings.Split(err.Error(), "=")[1]
	if err = s.guardRoot(st); err != nil {
		t.Fatal(err)
	}
	old := manifest{Entries: []entry{{Path: "x"}, {Path: "y"}}}
	next := manifest{Delete: true}
	err = s.deleteGuard(old, next, nil, nil, exclusionRules{})
	if err == nil {
		t.Fatal("empty inventory accepted")
	}
	s.Files.Approve = strings.Split(err.Error(), "=")[1]
	if err = s.deleteGuard(old, next, nil, nil, exclusionRules{}); err != nil {
		t.Fatal(err)
	}
	s.Generation++
	if s.deleteGuard(old, next, nil, nil, exclusionRules{}) == nil {
		t.Fatal("reused old approval")
	}
}
func TestDirectionFileHistory(t *testing.T) {
	s := settings{Generation: 1, NodeDir: t.TempDir(), Files: &fileConfig{Root: t.TempDir()}}
	old := entry{Path: "old", Hash: "one", Identity: "first-host"}
	kept := entry{Path: "retired", Hash: "old"}
	h := inventory{Tree: manifest{Entries: []entry{old}}, Local: map[string]string{"old": "second-host"}, Retired: map[string]entry{"retired": kept}}
	now := manifest{Entries: []entry{kept, {Path: "new", Hash: "two", Identity: "second-host"}}}
	visible := s.visible(now, h)
	if len(visible.Entries) != 1 || !visible.Moves["old"] || visible.Entries[0].Path != "new" {
		t.Fatal(visible)
	}
	now.Entries[0].Hash = "changed"
	if len(s.visible(now, h).Entries) != 2 {
		t.Fatal("suppressed a changed file")
	}
	if !changedPath("a/b/c", map[string]bool{"a": true}) || changedPath("abc", map[string]bool{"a": true}) {
		t.Fatal("path matching")
	}
}
func TestBackupWithoutWebRoot(t *testing.T) {
	s := settings{NodeDir: t.TempDir(), Files: &fileConfig{Root: filepath.Join(t.TempDir(), "absent")}}
	s.Backup = &backupConfig{Dir: filepath.Join(t.TempDir(), "private"), Keep: 1, MaxMB: 1}
	dir, err := s.backupDir()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, stamp := range []time.Time{now, now.Add(-time.Hour), now.Add(-2 * time.Hour)} {
		if err = os.WriteFile(filepath.Join(dir, "locsync-full-"+stamp.Format(backupLayout)+".sql.gz"), make([]byte, 1<<20), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.trimArchives(dir, now, false); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || !strings.Contains(entries[0].Name(), now.Format(backupLayout)) {
		t.Fatal(entries)
	}
}
