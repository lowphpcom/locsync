package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	r "github.com/go-mysql-org/go-mysql/replication"
)

// Filtering the last table of a multi-table statement can remove STMT_END_F.
// Transfer that bit to the last retained row event and refresh its checksum.
func closeStatement(b *batch, start int, crc bool) error {
	for i := len(b.Events) - 1; i >= start; i-- {
		p := b.Events[i]
		if len(p) < 27 {
			return errors.New("short binlog event")
		}
		if r.EventType(p[4]) == r.TABLE_MAP_EVENT {
			continue
		}
		switch r.EventType(p[4]) {
		case r.WRITE_ROWS_EVENTv1, r.WRITE_ROWS_EVENTv2, r.UPDATE_ROWS_EVENTv1, r.UPDATE_ROWS_EVENTv2, r.DELETE_ROWS_EVENTv1, r.DELETE_ROWS_EVENTv2, r.MARIADB_WRITE_ROWS_COMPRESSED_EVENT_V1, r.MARIADB_UPDATE_ROWS_COMPRESSED_EVENT_V1, r.MARIADB_DELETE_ROWS_COMPRESSED_EVENT_V1:
		default:
			return errors.New("unsupported filtered statement")
		}
		p[25] |= r.RowsEventStmtEndFlag
		if crc {
			binary.LittleEndian.PutUint32(p[len(p)-4:], crc32.ChecksumIEEE(p[:len(p)-4]))
		}
		b.Events = b.Events[:i+1]
		return nil
	}
	b.Events = b.Events[:start]
	return nil
}

func emptyTarget(c *client.Conn) error {
	for _, sql := range []string{
		"SELECT 1 FROM information_schema.TABLES WHERE TABLE_SCHEMA NOT IN ('mysql','sys','information_schema','performance_schema','_locsync') LIMIT 1",
		"SELECT 1 FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA NOT IN ('mysql','sys','information_schema','performance_schema','_locsync') LIMIT 1",
		"SELECT 1 FROM information_schema.EVENTS WHERE EVENT_SCHEMA NOT IN ('mysql','sys','information_schema','performance_schema','_locsync') LIMIT 1",
	} {
		result, err := query(c, sql)
		if err != nil {
			return err
		}
		if len(result) > 0 {
			return errors.New("destination is not empty; refusing initial import")
		}
	}
	return nil
}

const progressDDL = "CREATE TABLE _locsync.progress (id TINYINT PRIMARY KEY,stream_id CHAR(64) NOT NULL,gtid TEXT NOT NULL) ENGINE=InnoDB"

func current(c *client.Conn, key string) (string, error) {
	rows, err := query(c, "SELECT 1 FROM information_schema.SCHEMATA WHERE SCHEMA_NAME='_locsync'")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", emptyTarget(c)
	}
	rows, err = query(c, "SELECT stream_id,gtid FROM _locsync.progress WHERE id=1")
	if err != nil {
		return "", err
	}
	if len(rows) != 1 || rows[0][0] != key || rows[0][1] == "" {
		return "", errors.New("incomplete import or different source/filter; inspect _locsync.progress")
	}
	return rows[0][1], nil
}

func (s settings) restore(f *os.File, a archive) error {
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	c, err := s.Sync.connect()
	if err != nil {
		return err
	}
	defer c.Close()
	if err = emptyTarget(c); err != nil {
		return err
	}
	// A durable incomplete marker prevents automatic destructive retries after partial SQL import.
	if err = execute(c, "CREATE DATABASE _locsync"); err != nil {
		return err
	}
	if err = execute(c, progressDDL); err != nil {
		return err
	}
	if err = execute(c, "INSERT INTO _locsync.progress VALUES (1,?,'')", a.Key); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.Sync.SnapshotTimeout)*time.Second)
	defer cancel()
	if err = s.tool(ctx, gz, nil, "--binary-mode", "--skip-reconnect", "--local-infile=0", "--default-character-set=utf8mb4"); err != nil {
		return fmt.Errorf("incomplete mariadb import: %w", err)
	}
	done, err := s.Sync.connect()
	if err != nil {
		return err
	}
	defer done.Close()
	return advance(done, a.Key, "", a.GTID)
}

func advance(c *client.Conn, key, before, after string) error {
	result, err := c.Execute("UPDATE _locsync.progress SET gtid=? WHERE id=1 AND stream_id=? AND gtid=?", after, key, before)
	if err != nil {
		return err
	}
	defer result.Close()
	if result.AffectedRows != 1 {
		return errors.New("destination progress changed")
	}
	return nil
}

func replay(c *client.Conn, payload []byte) error {
	return execute(c, "BINLOG '"+base64.StdEncoding.EncodeToString(payload)+"'")
}

// Only native table-map and row events are accepted. Never forward SQL query events.
func apply(c *client.Conn, key, previous string, b batch, filter selection) (string, error) {
	pos, err := mysql.ParseMariadbGTIDSet(previous)
	if err != nil {
		return "", err
	}
	g, err := mysql.ParseMariadbGTID(b.GTID)
	if err != nil || g.String() != b.GTID {
		return "", errors.New("invalid transaction GTID")
	}
	if old := pos.(*mysql.MariadbGTIDSet).Sets[g.DomainID]; old != nil && old.SequenceNumber >= g.SequenceNumber {
		return "", errors.New("stale transaction")
	}
	if err = pos.Update(b.GTID); err != nil {
		return "", err
	}
	if err = execute(c, "START TRANSACTION"); err != nil {
		return "", err
	}
	committed := false
	defer func() {
		if !committed {
			_ = execute(c, "ROLLBACK")
		}
	}()
	if len(b.Events) > 0 {
		parser := r.NewBinlogParser()
		parser.SetFlavor("mariadb")
		parser.SetVerifyChecksum(true)
		if len(b.Format) < 19 || r.EventType(b.Format[4]) != r.FORMAT_DESCRIPTION_EVENT {
			return "", errors.New("missing binlog format")
		}
		if _, err = parser.Parse(b.Format); err != nil {
			return "", err
		}
		if err = replay(c, b.Format); err != nil {
			return "", err
		}
		var stmt bytes.Buffer
		for _, p := range b.Events {
			event, err := parser.Parse(p)
			if err != nil {
				return "", err
			}
			stmt.Write(p)
			switch row := event.Event.(type) {
			case *r.TableMapEvent:
				if !filter.includes(string(row.Schema), string(row.Table)) {
					return "", errors.New("table outside subscription")
				}
			case *r.RowsEvent:
				if row.Flags&r.RowsEventStmtEndFlag != 0 {
					if err = replay(c, stmt.Bytes()); err != nil {
						return "", err
					}
					stmt.Reset()
				}
			default:
				return "", errors.New("unexpected replication event")
			}
		}
		if stmt.Len() != 0 {
			return "", errors.New("partial statement")
		}
	}
	if err = advance(c, key, previous, pos.String()); err != nil {
		return "", err
	}
	if err = execute(c, "COMMIT"); err != nil {
		return "", err
	}
	committed = true
	return pos.String(), nil
}
