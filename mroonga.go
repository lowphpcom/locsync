package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	r "github.com/go-mysql-org/go-mysql/replication"
)

func supportsMroonga(c *client.Conn) (bool, error) {
	rows, err := query(c, "SELECT 1 FROM information_schema.ENGINES WHERE ENGINE='Mroonga' AND SUPPORT IN ('YES','DEFAULT')")
	return len(rows) != 0, err
}

// MariaDB writes an extra local GTID for each nontransactional statement,
// independently of the InnoDB commit that records _locsync.progress.
func mroongaStatements(b batch) (int, error) {
	n, last := 0, -1
	for _, i := range b.Mroonga {
		if i <= last || i >= len(b.Events) || len(b.Events[i]) < 27 {
			return 0, errors.New("invalid Mroonga event index")
		}
		last = i
		event := b.Events[i]
		if r.EventType(event[4]) != r.TABLE_MAP_EVENT && binary.LittleEndian.Uint16(event[25:])&r.RowsEventStmtEndFlag != 0 {
			n++
		}
	}
	return n, nil
}

type pendingMroonga struct {
	Stream, Before, GTID string
}

// A crash can leave nontransactional rows committed before progress advances.
// Never replay an ambiguous write automatically.
func (s settings) checkPendingMroonga(stream, pos string) error {
	path := filepath.Join(s.NodeDir, "mroonga-pending.json")
	var pending pendingMroonga
	if err := readJSON(path, &pending); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	applied, readErr := mysql.ParseMariadbGTIDSet(pos)
	required, gtidErr := mysql.ParseMariadbGTIDSet(pending.GTID)
	if pending.Stream != stream || !validPosition(pending.Before) || readErr != nil || gtidErr != nil ||
		required.IsEmpty() || equalPosition(pending.Before, pos) || !applied.Contain(required) {
		return fmt.Errorf("interrupted Mroonga write at %s: reconcile the table before retrying", pending.GTID)
	}
	return os.Remove(path)
}

func mroongaTables(c *client.Conn, filter selection) ([][2]string, error) {
	rows, err := query(c, "SELECT TABLE_SCHEMA,TABLE_NAME FROM information_schema.TABLES WHERE ENGINE='Mroonga' ORDER BY TABLE_SCHEMA,TABLE_NAME")
	if err != nil {
		return nil, err
	}
	var selected [][2]string
	for _, row := range rows {
		if filter.includes(row[0], row[1]) {
			selected = append(selected, [2]string{row[0], row[1]})
		}
	}
	return selected, nil
}

// An existing GTID checkpoint may predate Mroonga support. Refuse to
// acknowledge deltas for a missing baseline or a substituted storage engine.
func checkMroongaTables(c *client.Conn, hello message) error {
	if len(hello.MroongaTables) == 0 {
		return nil
	}
	tables, err := mroongaTables(c, hello.Include)
	if err != nil {
		return err
	}
	have := make(map[[2]string]bool, len(tables))
	for _, t := range tables {
		have[t] = true
	}
	for _, t := range hello.MroongaTables {
		if !have[t] {
			return fmt.Errorf("missing Mroonga baseline for %s.%s: restore the table at the applied GTID before resuming", t[0], t[1])
		}
	}
	return nil
}

// Keep the GTID even when every row is filtered. A mixed statement needs
// STMT_END_F on its last retained row, including a corrected CRC if present.
func withoutMroonga(raw []byte, mb int64) ([]byte, error) {
	b, err := unpack(raw, mb)
	if err != nil || len(b.Mroonga) == 0 {
		return raw, err
	}
	events := b.Events
	b.Events = nil
	start, skipped := 0, 0
	for i, event := range events {
		drop := skipped < len(b.Mroonga) && b.Mroonga[skipped] == i
		if drop {
			skipped++
		} else {
			b.Events = append(b.Events, event)
		}
		if r.EventType(event[4]) == r.TABLE_MAP_EVENT {
			continue
		}
		if len(event) < 27 {
			return nil, errors.New("short row event")
		}
		if binary.LittleEndian.Uint16(event[25:])&r.RowsEventStmtEndFlag != 0 {
			if drop {
				if err = closeStatement(&b, start, b.CRC); err != nil {
					return nil, err
				}
			}
			start = len(b.Events)
		}
	}
	if skipped != len(b.Mroonga) || start != len(b.Events) {
		return nil, errors.New("invalid Mroonga event boundaries")
	}
	b.Mroonga, b.CRC = nil, false
	return pack(b, mb)
}
