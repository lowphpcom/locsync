package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSwitchProfiles(t *testing.T) {
	for _, tc := range []struct{ base, reverse, want string }{
		{"sender", `{"listen_host":"10.0.0.1","listen_port":20123,"max_connections":8,"tool":"/bin/mariadb"}`, "receiver"},
		{"receiver", `{"target_host":"10.0.0.1","target_port":20123,"source_port":20124,"file_source_port":20125,"tool":"/bin/mariadb-dump","include":{},"retry_seconds":5,"server_id":101,"exclude_files":["*.tmp"]}`, "sender"},
	} {
		b, err := os.ReadFile(filepath.Join(tc.base, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "config.json")
		put := func(p string) {
			data := strings.Replace(string(b), "{", `{"reverse":`+p+",", 1)
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		put(tc.reverse)
		base, err := readSettings(path)
		if err != nil {
			t.Fatal(err)
		}
		rev := base.atGeneration(1)
		if rev.Role != tc.want || rev.address() != "10.0.0.1:20123" || rev.NodeDir != base.NodeDir || rev.PeerCert != base.PeerCert || rev.Sync.Socket != base.Sync.Socket || rev.Files.Root != base.Files.Root {
			t.Fatal("reverse settings")
		}
		if rev.Role == "sender" && (rev.Files.SourcePort != 20125 || rev.SourcePort != 20124 || len(rev.Files.ExcludeFiles) != 1) {
			t.Fatal("reverse file settings")
		}
		if base.atGeneration(2).Role != tc.base || base.Sync.Tool == rev.Sync.Tool || base.Files.SourcePort != 0 {
			t.Fatal("mutated base")
		}
		put("{}")
		if _, err := readSettings(path); err == nil {
			t.Fatal("accepted incomplete reverse settings")
		}
	}
}

func TestFollowRestartAndRetry(t *testing.T) {
	base := settings{NodeDir: t.TempDir(), Role: "sender", Sync: &syncConfig{}, Reverse: &reverseProfile{ListenHost: "10.0.0.1", ListenPort: 22222}}
	s := base
	if db, err := s.changeDirection(false, "receiver"); err == nil {
		db.Close()
		t.Fatal("uninitialized switch")
	}
	for _, op := range []string{"", "receiver", "", "receiver"} {
		s = base
		db, err := s.changeDirection(false, op)
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
		if op == "receiver" && (s.Role != "receiver" || s.Generation != 1) {
			t.Fatal("repeat advanced generation")
		}
		if s.Generation == 1 && s.address() != "10.0.0.1:22222" {
			t.Fatal("wrong listener")
		}
	}
	s = base
	db, err := s.openDirection(false)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if s.Role != "receiver" || s.Generation != 1 {
		t.Fatal("restart lost direction")
	}
}
