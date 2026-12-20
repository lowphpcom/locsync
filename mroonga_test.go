package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	r "github.com/go-mysql-org/go-mysql/replication"
)

func TestMroongaDelivery(t *testing.T) {
	s := sourceConfig{selected: selection{"app": {}}, mroonga: map[[2]string]bool{{"app", "search"}: true}}
	main := &r.TableMapEvent{Schema: []byte("app"), Table: []byte("main")}
	search := &r.TableMapEvent{Schema: []byte("app"), Table: []byte("search")}
	if !s.included(search) || !s.included(main) || s.included(&r.TableMapEvent{Schema: []byte("other")}) {
		t.Fatal("wrong capture scope")
	}
	event := func(kind r.EventType, end bool) []byte {
		p := make([]byte, 40)
		p[4] = byte(kind)
		if end {
			binary.LittleEndian.PutUint16(p[25:], r.RowsEventStmtEndFlag)
		}
		binary.LittleEndian.PutUint32(p[36:], crc32.ChecksumIEEE(p[:36]))
		return p
	}
	for _, mixed := range []bool{false, true} {
		b := batch{GTID: "0-11-8"}
		if mixed {
			s.appendEvent(&b, main, event(r.TABLE_MAP_EVENT, false), true)
		}
		s.appendEvent(&b, search, event(r.TABLE_MAP_EVENT, false), true)
		if mixed {
			s.appendEvent(&b, main, event(r.WRITE_ROWS_EVENTv1, false), true)
		}
		s.appendEvent(&b, search, event(r.UPDATE_ROWS_EVENTv1, true), true)
		s.appendEvent(&b, search, event(r.TABLE_MAP_EVENT, false), true)
		s.appendEvent(&b, search, event(r.DELETE_ROWS_EVENTv1, true), true)
		raw, err := pack(b, 1)
		if err != nil {
			t.Fatal(err)
		}
		full, err := unpack(raw, 1)
		if err != nil || len(full.Events) != len(b.Events) {
			t.Fatal("lost Mroonga events", err)
		}
		if n, err := mroongaStatements(full); err != nil || n != 2 {
			t.Fatal("wrong number of extra local GTIDs", n, err)
		}
		filtered, err := withoutMroonga(raw, 1)
		if err != nil {
			t.Fatal(err)
		}
		got, err := unpack(filtered, 1)
		if err != nil || got.GTID != b.GTID || len(got.Mroonga) != 0 {
			t.Fatal("lost commit boundary", err)
		}
		if mixed {
			if len(got.Events) != 2 || !bytes.Equal(got.Events[0], b.Events[0]) || !bytes.Equal(got.Events[1], event(r.WRITE_ROWS_EVENTv1, true)) {
				t.Fatal("bad filtered statement or CRC")
			}
		} else if len(got.Events) != 0 {
			t.Fatal("sent unsupported rows")
		}
	}
}

func TestPendingMroonga(t *testing.T) {
	s := settings{NodeDir: t.TempDir()}
	file := filepath.Join(s.NodeDir, "mroonga-pending.json")
	if err := os.WriteFile(file, []byte(`{"Stream":"pair","Before":"0-1-3","GTID":"0-1-4"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, pos := range []string{"0-1-3", "0-1-2", "1-1-4", "bad"} {
		if s.checkPendingMroonga("pair", pos) == nil {
			t.Fatal("allowed ambiguous replay", pos)
		}
	}
	if s.checkPendingMroonga("other", "0-1-4") == nil {
		t.Fatal("accepted a different stream")
	}
	if err := s.checkPendingMroonga("pair", "0-1-4"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("committed marker was not cleared", err)
	}
}
