package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
)

// Only a digest crosses the connection. SQL must be supplied by the local operator.
type change struct{ Database, Digest string }
type migration struct {
	Database string `json:"database"`
	SQL      string `json:"sql,omitempty"`
	Applied  string `json:"applied_sha256,omitempty"`
}

func identify(schema, sql []byte) *change {
	h := sha256.New()
	h.Write(schema)
	h.Write([]byte{0})
	h.Write(sql)
	return &change{string(schema), fmt.Sprintf("%x", h.Sum(nil))}
}
func quoteID(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}

var allowedMigration = regexp.MustCompile("(?i)^\\s*(CREATE|ALTER)\\s+TABLE\\s+")

func (s settings) migrate(c *client.Conn, key, previous string, b batch) (string, error) {
	change := b.SchemaChange
	pos, err := mysql.ParseMariadbGTIDSet(previous)
	if err != nil {
		return "", err
	}
	g, err := mysql.ParseMariadbGTID(b.GTID)
	if err != nil || g.String() != b.GTID || len(b.Events) != 0 || len(change.Digest) != 64 {
		return "", errors.New("invalid DDL marker")
	}
	if old := pos.(*mysql.MariadbGTIDSet).Sets[g.DomainID]; old != nil && old.SequenceNumber >= g.SequenceNumber {
		return "", errors.New("stale DDL marker")
	}
	if err = pos.Update(b.GTID); err != nil {
		return "", err
	}
	a, ok := s.Sync.DDL[b.GTID]
	if !ok || a.Database != change.Database || (a.SQL == "") == (a.Applied == "") {
		return "", fmt.Errorf("DDL blocked: GTID %s database %q sha256 %s; review on receiver", b.GTID, change.Database, change.Digest)
	}
	mark := filepath.Join(s.NodeDir, "ddl-pending.json")
	if a.SQL != "" {
		if !allowedMigration.MatchString(a.SQL) || !business(a.Database) || a.Database == "" || identify([]byte(a.Database), []byte(a.SQL)).Digest != change.Digest {
			return "", errors.New("DDL does not match local approved CREATE/ALTER TABLE")
		}
		var pending string
		err = readJSON(mark, &pending)
		if err != nil && !os.IsNotExist(err) {
			return "", err
		}
		id := key + "/" + b.GTID
		if pending == id {
			return "", errors.New("interrupted DDL: verify schema before recording applied_sha256")
		}
		db, err := s.Sync.connect()
		if err != nil {
			return "", err
		}
		defer db.Close()
		if err = execute(db, "USE "+quoteID(a.Database)); err != nil {
			return "", err
		}
		if err = writeJSON(mark, id); err != nil {
			return "", err
		}
		if err = execute(db, a.SQL); err != nil {
			return "", fmt.Errorf("inspect pending DDL: %w", err)
		}
	} else if a.Applied != change.Digest {
		return "", errors.New("manual DDL confirmation digest mismatch")
	}
	if err = advance(c, key, previous, pos.String()); err != nil {
		return "", err
	}
	_ = os.Remove(mark)
	return pos.String(), nil
}
