package main

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
)

type proof struct {
	Key, Position, Data, Files, Local string
	Mroonga                           bool
	Generation                        uint64
	Include                           selection
}

var counterPattern = regexp.MustCompile(" AUTO_INCREMENT=[0-9]+")

func dataProof(c *client.Conn, filter selection, mroonga bool) (string, error) {
	rows, err := query(c, "SELECT TABLE_SCHEMA,TABLE_NAME,COALESCE(ENGINE,'VIEW') FROM information_schema.TABLES ORDER BY BINARY TABLE_SCHEMA,BINARY TABLE_NAME")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, r := range rows {
		if !filter.includes(r[0], r[1]) || (!mroonga && strings.EqualFold(r[2], "Mroonga")) {
			continue
		}
		name := quoteID(r[0]) + "." + quoteID(r[1])
		schema, err := query(c, "SHOW CREATE TABLE "+name)
		if err != nil {
			return "", err
		}
		if len(schema) != 1 || len(schema[0]) < 2 {
			return "", errors.New("schema unavailable")
		}
		_ = enc.Encode([]string{r[0], r[1], counterPattern.ReplaceAllString(schema[0][1], "")})
		if r[2] == "VIEW" {
			continue
		}
		sums, err := query(c, "CHECKSUM TABLE "+name+" EXTENDED")
		if err != nil {
			return "", err
		}
		if len(sums) != 1 || len(sums[0]) < 2 || sums[0][1] == "" {
			return "", fmt.Errorf("no checksum for %s", name)
		}
		_ = enc.Encode(sums[0][1])
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
func binlogHead(c *client.Conn) (string, error) {
	rows, err := query(c, "SELECT @@global.gtid_binlog_pos")
	if err != nil {
		return "", err
	}
	if len(rows) != 1 {
		return "", errors.New("missing GTID")
	}
	return rows[0][0], nil
}
func (s settings) measure(p proof, freeze bool) (proof, error) {
	c, err := s.Sync.connect()
	if err != nil {
		return p, err
	}
	defer c.Close()
	p.Local, err = binlogHead(c)
	if err != nil {
		return p, err
	}
	if s.Role == "sender" {
		p.Position = p.Local
	} else {
		supported, e := supportsMroonga(c)
		if e != nil {
			return p, e
		}
		if p.Mroonga != supported {
			return p, errors.New("receiver Mroonga support changed; reconnect before verification")
		}
		rows, e := query(c, "SELECT stream_id,gtid FROM _locsync.progress WHERE id=1")
		if e != nil {
			return p, e
		}
		if len(rows) != 1 || rows[0][0] != p.Key || !equalPosition(rows[0][1], p.Position) {
			return p, errors.New("peer has not applied the final GTID")
		}
	}
	if p.Generation != s.Generation || !validPosition(p.Position) {
		return p, errors.New("wrong generation or missing GTID")
	}
	p.Data, err = dataProof(c, p.Include, p.Mroonga)
	if err != nil {
		return p, err
	}
	p.Files, err = s.fileProof(freeze)
	if err != nil {
		return p, err
	}
	after, err := binlogHead(c)
	if err != nil {
		return p, err
	}
	if p.Local != after {
		return p, errors.New("database changed during verification; pause writes and retry")
	}
	return p, nil
}
func (s settings) acceptProof(m message) error {
	p := m.Proof
	if p == nil || p.Include == nil {
		return errors.New("missing proof")
	}
	local, err := s.measure(*p, m.Kind == "seal")
	if err != nil {
		return err
	}
	if p.Data != local.Data {
		return errors.New("schema or table checksum mismatch")
	}
	if p.Files != local.Files {
		return errors.New("file inventories differ")
	}
	if m.Kind == "cancel" {
		path := filepath.Join(s.NodeDir, "seal.json")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return syncDir(s.NodeDir)
	}
	if m.Kind == "seal" {
		if !validPosition(local.Local) {
			return errors.New("standby needs a local binlog position")
		}
		if s.Reverse != nil {
			next := s.atGeneration(s.Generation + 1)
			if !sameScope(next.Sync.Include, p.Include) {
				return errors.New("reverse database scope differs")
			}
			if err = next.checkScope(); err != nil {
				return err
			}
		}
		return writeJSON(filepath.Join(s.NodeDir, "seal.json"), local)
	}
	return nil
}
func sameScope(a, b any) bool {
	l, _ := json.Marshal(a)
	r, _ := json.Marshal(b)
	return string(l) == string(r)
}
func (s settings) verifyPeer() error { return s.sendProof("verify") }
func (s settings) sendProof(action string) error {
	if s.Role != "sender" || s.Sync == nil {
		return errors.New("run this operation on the current sender")
	}
	cfg, rot, err := directionTLS(s.NodeDir, s.PeerCert, false, s.TLS, s.Generation%2 == 1)
	if err != nil {
		return err
	}
	s.localIdentity = rot.identity.Raw
	cfg.NextProtos = []string{s.channel(dbProtocol)}
	var h health
	if err := readJSON(filepath.Join(s.NodeDir, "status.json"), &h); err != nil {
		return err
	}
	p, err := s.measure(proof{Key: generationKey(rot.identity.Raw, s.Sync, s.Generation), Generation: s.Generation, Include: s.Sync.Include, Mroonga: h.Mroonga}, false)
	if err != nil {
		return err
	}
	raw, err := (&net.Dialer{Timeout: s.timeout()}).Dial("tcp", s.address())
	if err != nil {
		return err
	}
	c := tls.Client(raw, cfg)
	defer c.Close()
	c.SetDeadline(time.Now().Add(s.timeout()))
	if err = c.Handshake(); err != nil {
		return err
	}
	w := wire{c, time.Duration(s.Sync.SnapshotTimeout) * time.Second}
	if err = w.send(message{Kind: action, Proof: &p}); err != nil {
		return err
	}
	if _, err = w.expect("ack"); err != nil {
		return err
	}
	if action == "seal" {
		q, err := s.openSpool()
		if err != nil {
			return err
		}
		defer q.db.Close()
		if err = q.confirm(p.Position); err != nil {
			return fmt.Errorf("unconfirmed sender queue: %w", err)
		}
	}
	log.Printf("verified generation=%d GTID=%s tables=%s files=%s", s.Generation, p.Position, p.Data, p.Files)
	return nil
}
func (s settings) checkPromotion(h *handoff) error {
	old := s
	old.Role = "receiver"
	old.Generation--
	if err := s.checkScope(); err != nil {
		return err
	}
	if s.emergency {
		var cp checkpoint
		if err := readJSON(filepath.Join(s.NodeDir, "applied.json"), &cp); err != nil {
			return err
		}
		if cp.LocalDrift || cp.Stream != h.PreviousStream || !equalPosition(cp.Local, h.Start) || !equalPosition(cp.Position, h.PreviousEnd) || !sameScope(cp.Scope, s.Sync.Include) {
			return errors.New("emergency checkpoint differs from local history; reconcile offline")
		}
		if _, err := old.fileProof(true); err != nil {
			return err
		}
		log.Printf("EMERGENCY: source not verified; last applied %s at %s", cp.Position, cp.At)
		return nil
	}
	var p proof
	if err := readJSON(filepath.Join(s.NodeDir, "seal.json"), &p); err != nil {
		return fmt.Errorf("run follow on the fenced primary first: %w", err)
	}
	if p.Key != h.PreviousStream || p.Generation != old.Generation || !equalPosition(p.Position, h.PreviousEnd) || !equalPosition(p.Local, h.Start) || !sameScope(p.Include, s.Sync.Include) {
		return errors.New("promotion rejected: writes after seal, changed scope or stale checkpoint")
	}
	now, err := old.measure(p, true)
	if err != nil {
		return err
	}
	if now.Data != p.Data || now.Files != p.Files || now.Local != p.Local {
		return errors.New("standby differs from verified handover")
	}
	return nil
}

type checkpoint struct {
	LocalDrift              bool
	Mroonga                 bool
	Stream, Position, Local string
	Scope                   selection
	At                      time.Time
}

// A checkpoint joins two different binlog histories. A separate local write
// must not be silently folded into the next emergency promotion boundary.
func (s settings) saveApplied(c *client.Conn, m message, pos string, cp *checkpoint, window int, ddl bool) error {
	g, err := binlogHead(c)
	if err != nil {
		return err
	}
	drift := false
	if cp.Stream == m.Key {
		drift = cp.LocalDrift
		if cp.Position != pos && !ddl && cp.Local != "" {
			drift = drift || !localAdvance(cp.Local, g, window)
		}
	}
	*cp = checkpoint{LocalDrift: drift, Mroonga: m.Mroonga, Stream: m.Key, Position: pos, Local: g, Scope: m.Include, At: time.Now().UTC()}
	s.state.update(func(h *health) { h.LocalDrift = drift })
	return writeJSON(filepath.Join(s.NodeDir, "applied.json"), cp)
}
func localAdvance(from, to string, n int) bool {
	before, err := mysql.ParseMariadbGTIDSet(from)
	if err != nil {
		return false
	}
	after, err := mysql.ParseMariadbGTIDSet(to)
	if err != nil || !after.Contain(before) {
		return false
	}
	var diff uint64
	for id, g := range after.(*mysql.MariadbGTIDSet).Sets {
		if prev := before.(*mysql.MariadbGTIDSet).Sets[id]; prev != nil {
			diff += g.SequenceNumber - prev.SequenceNumber
		} else {
			diff += g.SequenceNumber
		}
	}
	return diff == uint64(n)
}
