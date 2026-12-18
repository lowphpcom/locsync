package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
)

type message struct {
	Handoff  *handoff `json:",omitempty"`
	Kind     string
	Key      string `json:",omitempty"`
	Include  selection
	Position string   `json:",omitempty"`
	Archive  *archive `json:",omitempty"`
	Offset   int64    `json:",omitempty"`
	Batch    *batch   `json:",omitempty"`
}
type wire struct {
	*tls.Conn
	wait time.Duration
}

func (w wire) send(m message) error {
	p, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(p) > 1<<30 {
		return errors.New("frame too large")
	}
	if err = w.SetWriteDeadline(time.Now().Add(w.wait)); err != nil {
		return err
	}
	if err = binary.Write(w, binary.BigEndian, uint32(len(p))); err != nil {
		return err
	}
	_, err = w.Write(p)
	return err
}
func (w wire) read(limit int64) (message, error) {
	var m message
	if err := w.SetReadDeadline(time.Now().Add(w.wait)); err != nil {
		return m, err
	}
	var n uint32
	if err := binary.Read(w, binary.BigEndian, &n); err != nil {
		return m, err
	}
	if n == 0 || int64(n) > limit {
		return m, errors.New("invalid frame length")
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(w, p); err != nil {
		return m, err
	}
	err := json.Unmarshal(p, &m)
	return m, err
}
func (w wire) expect(kind string) (message, error) {
	m, err := w.read(1 << 20)
	if err == nil && m.Kind != kind {
		err = fmt.Errorf("expected %s, received %s", kind, m.Kind)
	}
	return m, err
}

func (s settings) replicate(cfg *tls.Config, identityDER []byte) error {
	cfg.NextProtos = []string{s.channel("locsync/db/1")}
	// Reuse the pinned peer check with the database protocol negotiated.
	if s.Files != nil {
		if s.Role == "sender" {
			fc := cfg.Clone()
			// The verification callback uses the original pinned configuration.
			cfg.NextProtos = append(cfg.NextProtos, s.channel(fileProtocol))
			fc.NextProtos = []string{s.channel(fileProtocol)}
			if s.Generation == 0 {
				go s.watchFiles(fc)
			} else {
				s.fileTLS = fc
			}
		} else {
			cfg.NextProtos = append(cfg.NextProtos, s.channel(fileProtocol))
		}
	}
	if s.Role == "sender" {
		for {
			err := s.push(cfg, identityDER)
			log.Printf("sync stopped: %v; retry in %ds", err, s.Sync.Retry)
			time.Sleep(time.Duration(s.Sync.Retry) * time.Second)
		}
	}
	ln, err := net.Listen("tcp", s.address())
	if err != nil {
		return err
	}
	defer ln.Close()
	log.Println("receiver listening", ln.Addr())
	active := make(chan struct{}, 1)
	filesActive := make(chan struct{}, 1)
	fileState := new(fileReceiver)
	var accepted atomic.Bool
	slots := make(chan struct{}, s.MaxConnections)
	for {
		raw, err := ln.Accept()
		if err != nil {
			return err
		}
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			c := tls.Server(raw, cfg)
			defer c.Close()
			c.SetDeadline(time.Now().Add(s.timeout()))
			if err := c.Handshake(); err != nil {
				log.Print(err)
				return
			}
			if c.ConnectionState().NegotiatedProtocol == s.channel(fileProtocol) {
				if s.Generation > 0 && !accepted.Load() {
					return
				}
				select {
				case filesActive <- struct{}{}:
					defer func() { <-filesActive }()
				default:
					return
				}
				if err := s.receiveFiles(c, fileState); err != nil {
					log.Printf("files receive: %v", err)
				}
				return
			}
			select {
			case active <- struct{}{}:
				defer func() { <-active }()
			default:
				return
			}
			if err := s.receive(wire{c, time.Duration(s.Sync.SnapshotTimeout) * time.Second}, &accepted); err != nil {
				log.Printf("receive: %v", err)
			}
		}()
	}
}

// Preserve the original pairing certificate in the existing stream ID. TLS
// session certificates change independently of GTIDs and cached snapshots.
func streamKey(identityDER []byte, v *syncConfig) string {
	identity, _ := json.Marshal([]any{identityDER, v.Socket, v.Include})
	return fmt.Sprintf("%x", sha256.Sum256(identity))
}

func (s settings) push(cfg *tls.Config, identityDER []byte) error {
	d := net.Dialer{Timeout: s.timeout(), LocalAddr: &net.TCPAddr{Port: int(s.SourcePort)}}
	raw, err := d.Dial("tcp", s.address())
	if err != nil {
		return err
	}
	onlyDB := cfg.Clone()
	onlyDB.NextProtos = []string{s.channel("locsync/db/1")}
	c := tls.Client(raw, onlyDB)
	defer c.Close()
	c.SetDeadline(time.Now().Add(s.timeout()))
	if err = c.Handshake(); err != nil {
		return err
	}
	v := s.Sync
	w := wire{c, time.Duration(v.SnapshotTimeout) * time.Second}
	key := generationKey(identityDER, v, s.Generation)
	if err = w.send(message{Kind: "hello", Key: key, Include: v.Include, Handoff: s.handoff}); err != nil {
		return err
	}
	state, err := w.expect("state")
	if err != nil {
		return err
	}
	source := sourceConfig{Socket: v.Socket, User: v.User, Password: v.Password, ServerID: v.ServerID, Timeout: s.TimeoutSeconds, Limit: v.TxMB, selected: v.Include, Database: "subscription"}
	ctx := context.Background()
	if _, err = source.head(ctx); err != nil {
		return err
	}
	if s.Generation > 0 && state.Position == "" {
		return errors.New("refusing full import during handover")
	}
	if state.Position == "" {
		log.Println("preparing initial database snapshot")
		a, err := s.snapshot(key)
		if err != nil {
			return err
		}
		if err = w.send(message{Kind: "archive", Archive: &a}); err != nil {
			return err
		}
		ready, err := w.expect("offset")
		if err != nil {
			return err
		}
		if ready.Offset < 0 || ready.Offset > a.Size {
			return errors.New("invalid resume offset")
		}
		f, err := os.Open(filepath.Join(s.NodeDir, "snapshot.sql.gz"))
		if err != nil {
			return err
		}
		log.Printf("sending %d bytes from offset %d GTID %s", a.Size, ready.Offset, a.GTID)
		w.SetWriteDeadline(time.Now().Add(w.wait))
		_, err = io.CopyN(c, io.NewSectionReader(f, ready.Offset, a.Size-ready.Offset), a.Size-ready.Offset)
		f.Close()
		if err != nil {
			return err
		}
		state, err = w.expect("state")
		if err != nil {
			return err
		}
		if state.Position != a.GTID {
			return errors.New("import position mismatch")
		}
	}
	for _, name := range []string{"snapshot.sql.gz.json", "snapshot.sql.gz"} {
		if err = os.Remove(filepath.Join(s.NodeDir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	pos, err := mysql.ParseMariadbGTIDSet(state.Position)
	if err != nil || pos.IsEmpty() {
		return errors.New("missing replica GTID")
	}
	head, err := source.head(ctx)
	if err != nil {
		return err
	}
	end, err := mysql.ParseMariadbGTIDSet(head)
	if err != nil || !end.Contain(pos) {
		return errors.New("destination position outside source history")
	}
	db, err := v.connect()
	if err != nil {
		return err
	}
	tables, err := query(db, "SELECT TABLE_SCHEMA,TABLE_NAME FROM information_schema.TABLES WHERE ENGINE='Mroonga'")
	db.Close()
	if err != nil {
		return err
	}
	source.derived = map[[2]string]bool{}
	for _, t := range tables {
		source.derived[[2]string{t[0], t[1]}] = true
	}
	if err = w.send(message{Kind: "ping"}); err != nil {
		return err
	}
	ready, err := w.expect("ack")
	if err != nil {
		return err
	}
	if ready.Position != state.Position {
		return errors.New("unexpected receiver GTID")
	}
	if s.fileTLS != nil {
		s.fileOnce.Do(func() { go s.watchFiles(s.fileTLS) })
	}
	w.wait = s.timeout()
	return source.consume(ctx, pos, head, false, func(b batch) error {
		m := message{Kind: "ping"}
		if b.GTID != "" {
			if err := pos.Update(b.GTID); err != nil {
				return err
			}
			m = message{Kind: "transaction", Batch: &b}
		}
		if err := w.send(m); err != nil {
			return err
		}
		ack, err := w.expect("ack")
		if err != nil {
			return err
		}
		if ack.Position != pos.String() {
			return errors.New("commit acknowledgement mismatch")
		}
		if len(b.Changes) > 0 {
			log.Printf("replicated %s %v", b.GTID, b.Changes)
		}
		return nil
	})
}

func (s settings) receive(w wire, accepted *atomic.Bool) error {
	hello, err := w.expect("hello")
	if err != nil {
		return err
	}
	if len(hello.Key) != 64 {
		return errors.New("invalid stream key")
	}
	c, err := s.Sync.connect()
	if err != nil {
		return err
	}
	pos, err := s.receivePosition(c, hello)
	c.Close()
	if err != nil {
		return err
	}
	if err = w.send(message{Kind: "state", Position: pos}); err != nil {
		return err
	}
	if pos == "" {
		offer, err := w.expect("archive")
		if err != nil {
			return err
		}
		a := offer.Archive
		if a == nil || a.Key != hello.Key || a.Size <= 0 || a.Size > s.Sync.MaxMB<<20 || len(a.Hash) != 64 {
			return errors.New("invalid archive")
		}
		g, err := mysql.ParseMariadbGTIDSet(a.GTID)
		if err != nil || g.IsEmpty() {
			return errors.New("invalid archive GTID")
		}
		if err = s.download(w, *a); err != nil {
			return err
		}
		pos = a.GTID
		log.Println("initial import complete", pos)
		if err = w.send(message{Kind: "state", Position: pos}); err != nil {
			return err
		}
	}
	db, err := s.Sync.connect()
	if err != nil {
		return err
	}
	defer db.Close()
	w.wait = 3 * s.timeout()
	for {
		m, err := w.read((s.Sync.TxMB*2 + 1) << 20)
		if err != nil {
			return err
		}
		switch m.Kind {
		case "ping":
		case "transaction":
			if m.Batch == nil {
				return errors.New("missing transaction")
			}
			pos, err = apply(db, hello.Key, pos, *m.Batch, hello.Include)
			if err != nil {
				return fmt.Errorf("GTID %s: %w", m.Batch.GTID, err)
			}
		default:
			return errors.New("unexpected sync message")
		}
		accepted.Store(true)
		if err = w.send(message{Kind: "ack", Position: pos}); err != nil {
			return err
		}
	}
}

func (s settings) download(w wire, a archive) error {
	path := filepath.Join(s.NodeDir, "incoming.sql.gz.part")
	old, _ := os.ReadFile(path + ".sha256")
	flags := os.O_RDWR | os.O_CREATE
	if string(old) != a.Hash {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = os.WriteFile(path+".sha256", []byte(a.Hash), 0600); err != nil {
		return err
	}
	off, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if off > a.Size {
		return errors.New("oversized partial archive")
	}
	if err = w.send(message{Kind: "offset", Offset: off}); err != nil {
		return err
	}
	w.SetReadDeadline(time.Now().Add(w.wait))
	if _, err = io.CopyN(f, w.Conn, a.Size-off); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = verify(f, a); err != nil {
		_ = f.Truncate(0)
		return err
	}
	if err = s.restore(f, a); err != nil {
		return err
	}
	f.Close()
	os.Remove(path)
	os.Remove(path + ".sha256")
	return nil
}
