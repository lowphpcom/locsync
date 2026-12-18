package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalAdvance(t *testing.T) {
	for _, c := range []struct {
		end   string
		count int
		ok    bool
	}{
		{"0-1-4,2-3-4", 2, true},
		{"0-1-5,2-3-4", 2, false},
		{"0-1-2,2-3-5", 1, true},
		{"0-1-2", 0, false},
	} {
		if localAdvance("0-1-2,2-3-4", c.end, c.count) != c.ok {
			t.Fatal(c)
		}
	}
}

func TestWireTransaction(t *testing.T) {
	b := batch{GTID: "0-17-55", Format: []byte{1, 2, 3}, Events: [][]byte{bytes.Repeat([]byte{27}, 300), bytes.Repeat([]byte{77}, 1<<20)}}
	raw, err := pack(b, 2)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := unpack(raw, 2)
	if err != nil || len(restored.Events) != 2 || !bytes.Equal(b.Events[1], restored.Events[1]) || restored.GTID != b.GTID {
		t.Fatal("wire mismatch", err)
	}
	if _, err = unpack(raw, 1); err == nil {
		t.Fatal("accepted oversized batch")
	}
	for _, p := range [][]byte{raw[:2], raw[:len(raw)-1], {255, 255, 255, 255}} {
		if _, err = unpack(p, 2); err == nil {
			t.Fatal("accepted incomplete batch")
		}
	}
	b = batch{GTID: "0-17-56", SchemaChange: identify([]byte("shop"), []byte("alter table t add col int"))}
	raw, err = pack(b, 1)
	if err != nil {
		t.Fatal(err)
	}
	out, err := unpack(raw, 1)
	if err != nil || out.SchemaChange == nil || *out.SchemaChange != *b.SchemaChange || bytes.Contains(raw, []byte("alter table")) {
		t.Fatal("unexpected DDL contents", err)
	}
}
func TestPrivatePaths(t *testing.T) {
	root := t.TempDir()
	s := settings{Files: &fileConfig{Root: root}, NodeDir: filepath.Join(root, "state")}
	if s.isolate("") == nil {
		t.Fatal("nested node accepted")
	}
	s.NodeDir = t.TempDir()
	if s.isolate(filepath.Join(root, "config.json")) == nil {
		t.Fatal("configuration in public tree")
	}
	s.PeerCert = filepath.Join(root, "peer.crt")
	if s.isolate("") == nil {
		t.Fatal("pairing in public tree")
	}
	s.PeerCert = filepath.Join(s.NodeDir, "peer.crt")
	s.Files.Root = filepath.Join(root, "currently-unmounted")
	if err := s.isolate(""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.NodeDir, "peer.crt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
}
func TestBackupAndSpoolLimits(t *testing.T) {
	v := syncConfig{Socket: "/socket", Tool: "/tool", User: "db", ServerID: 2, Retry: 1, Include: selection{}, SnapshotTimeout: 30, MaxMB: 30, TxMB: 8, QueueMB: 1}
	if v.validate("sender") == nil {
		t.Fatal("accepted queue smaller than one transaction")
	}
	v.QueueMB = 64
	if err := v.validate("sender"); err != nil {
		t.Fatal(err)
	}
	if v.Window == 0 || v.IOTimeout == 0 {
		t.Fatal("missing defaults")
	}
	if (backupConfig{Enabled: true, Keep: 1, Interval: 1, MaxMB: -1}).validate() == nil {
		t.Fatal("negative retention size accepted")
	}
}
