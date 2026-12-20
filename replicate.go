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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
)

const dbProtocol = "locsync/db/3"

type message struct {
	Mroonga       bool        `json:",omitempty"`
	MroongaTables [][2]string `json:",omitempty"`
	Handoff       *handoff    `json:",omitempty"`
	Kind          string
	Key           string `json:",omitempty"`
	Include       selection
	Position      string   `json:",omitempty"`
	Archive       *archive `json:",omitempty"`
	Offset        int64    `json:",omitempty"`
	Size          int64    `json:",omitempty"`
	More          bool     `json:",omitempty"`
	Proof         *proof   `json:",omitempty"`
	Problem       string   `json:",omitempty"`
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
	if err == nil && m.Kind == "error" {
		return m, errors.New(m.Problem)
	}
	if err == nil && m.Kind != kind {
		err = fmt.Errorf("expected %s, received %s", kind, m.Kind)
	}
	return m, err
}

func copyStream(dst io.Writer, src io.Reader, c *tls.Conn, n int64, wait time.Duration, sending bool) error {
	for n > 0 {
		if sending {
			c.SetWriteDeadline(time.Now().Add(wait))
		} else {
			c.SetReadDeadline(time.Now().Add(wait))
		}
		size := min(n, int64(1<<20))
		if _, err := io.CopyN(dst, src, size); err != nil {
			return err
		}
		n -= size
	}
	return nil
}

// VerifyConnection checks the original configuration. Register every enabled
// channel before cloning and constrain each outgoing connection to just one.
func (s settings) configureChannels(cfg *tls.Config) {
	cfg.NextProtos = []string{s.channel(dbProtocol)}
	if s.Files != nil {
		cfg.NextProtos = append(cfg.NextProtos, s.channel(fileProtocol))
	}
	if s.remoteBackups() {
		cfg.NextProtos = append(cfg.NextProtos, s.channel(backupProtocol))
	}
}

func (s settings) onlyChannel(cfg *tls.Config, name string) *tls.Config {
	c := cfg.Clone()
	c.NextProtos = []string{s.channel(name)}
	return c
}

func (s settings) replicate(cfg *tls.Config, identityDER []byte) error {
	s.configureChannels(cfg)
	if s.Role == "sender" {
		start := sync.OnceFunc(func() {
			if s.Files != nil {
				go s.watchFiles(s.onlyChannel(cfg, fileProtocol))
			}
			if s.remoteBackups() {
				go s.pushBackups(s.onlyChannel(cfg, backupProtocol))
			}
		})
		dbTLS := s.onlyChannel(cfg, dbProtocol)
		for {
			err := s.push(dbTLS, identityDER, start)
			s.state.update(func(h *health) { h.Database = fmt.Sprint(err) })

			delay := time.Duration(s.Sync.Retry) * time.Second
			if strings.Contains(fmt.Sprint(err), "DDL") || strings.Contains(fmt.Sprint(err), "handover stopped") {
				s.state.update(func(h *health) { h.Blocked = fmt.Sprint(err) })
				delay = max(delay, 15*time.Second)
			}
			log.Printf("sync stopped: %v; retry in %s", err, delay)
			time.Sleep(delay)
		}
	}
	ln, err := net.Listen("tcp", s.address())
	if err != nil {
		return err
	}
	defer ln.Close()
	log.Println("receiver listening", ln.Addr())
	s.state.update(func(h *health) { h.Database = "listening" })
	s.state.flush()
	active := make(chan struct{}, 1)
	filesActive := make(chan struct{}, 1)
	backupActive := make(chan struct{}, 1)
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
			if c.ConnectionState().NegotiatedProtocol == s.channel(backupProtocol) {
				if !accepted.Load() || !s.remoteBackups() {
					return
				}
				select {
				case backupActive <- struct{}{}:
					defer func() { <-backupActive }()
				default:
					return
				}
				w := wire{c, s.timeout()}
				if err := s.receiveBackup(w); err != nil {
					s.state.remoteFailure(err)
					_ = w.send(message{Kind: "error", Problem: err.Error()})
				}
				return
			}
			if c.ConnectionState().NegotiatedProtocol == s.channel(fileProtocol) {
				if !accepted.Load() {
					return
				}
				select {
				case filesActive <- struct{}{}:
					defer func() { <-filesActive }()
				default:
					return
				}
				if err := s.receiveFiles(c, fileState); err != nil {
					s.state.update(func(h *health) { h.Files = err.Error() })
					log.Printf("files receive: %v", err)
				}
				return
			}
			w := wire{c, s.timeout()}
			hello, err := w.read(1 << 20)
			if err != nil {
				return
			}
			w.wait = time.Duration(s.Sync.SnapshotTimeout) * time.Second
			if hello.Kind == "verify" || hello.Kind == "seal" || hello.Kind == "cancel" {
				select {
				case filesActive <- struct{}{}:
					defer func() { <-filesActive }()
				default:
					_ = w.send(message{Kind: "error", Problem: "files busy, retry verification"})
					return
				}
				if hello.Kind != "verify" {
					select {
					case active <- struct{}{}:
						defer func() { <-active }()
					default:
						_ = w.send(message{Kind: "error", Problem: "database busy, retry handover"})
						return
					}
				}
				if err = s.acceptProof(hello); err != nil {
					_ = w.send(message{Kind: "error", Problem: err.Error()})
				} else {
					_ = w.send(message{Kind: "ack"})
				}
				return
			}
			if hello.Kind != "hello" {
				return
			}
			select {
			case active <- struct{}{}:
				defer func() { <-active }()
			default:
				return
			}
			if err := s.receive(w, &accepted, hello); err != nil {
				s.state.update(func(h *health) {
					h.Database = err.Error()
					if strings.Contains(err.Error(), "DDL") {
						h.Blocked = err.Error()
					}
				})
				_ = w.send(message{Kind: "error", Problem: err.Error()})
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

func (s settings) push(cfg *tls.Config, identityDER []byte, start func()) error {
	d := net.Dialer{Timeout: s.timeout(), LocalAddr: &net.TCPAddr{Port: int(s.SourcePort)}}
	raw, err := d.Dial("tcp", s.address())
	if err != nil {
		return err
	}
	c := tls.Client(raw, cfg)
	defer c.Close()
	c.SetDeadline(time.Now().Add(s.timeout()))
	if err = c.Handshake(); err != nil {
		return err
	}
	v := s.Sync
	w := wire{c, time.Duration(v.SnapshotTimeout) * time.Second}
	key := generationKey(identityDER, v, s.Generation)
	db, err := v.connect()
	if err != nil {
		return err
	}
	tables, err := mroongaTables(db, v.Include)
	db.Close()
	if err != nil {
		return err
	}
	if err = w.send(message{Kind: "hello", Key: key, Include: v.Include, Handoff: s.handoff, MroongaTables: tables}); err != nil {
		return err
	}
	state, err := w.expect("state")
	if err != nil {
		return err
	}
	mroonga := state.Mroonga
	log.Printf("receiver Mroonga support=%t, selected Mroonga tables=%d", mroonga, len(tables))
	s.state.update(func(h *health) { h.Mroonga = mroonga })
	source := sourceConfig{Socket: v.Socket, User: v.User, Password: v.Password, ServerID: v.ServerID, Timeout: s.TimeoutSeconds, Limit: v.TxMB, selected: v.Include, Database: "subscription"}
	ctx := context.Background()
	if _, err = source.head(ctx); err != nil {
		return err
	}
	if s.Generation > 0 && state.Position == "" {
		return errors.New("refusing full import during handover")
	}
	if state.Position == "" {
		mark, err := s.out.mark()
		if err != nil {
			return err
		}
		if mark.Read != "" {
			return errors.New("target lost progress; rebuild into a fresh node pair before reinitializing")
		}
		log.Println("preparing initial database snapshot")
		a, err := s.snapshot(key, mroonga, tables)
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
	if err = s.out.confirm(state.Position); err != nil {
		return err
	}
	if err = w.send(message{Kind: "ping", Position: head}); err != nil {
		return err
	}
	ready, err := w.expect("ack")
	if err != nil {
		return err
	}
	if ready.Position != state.Position {
		return errors.New("unexpected receiver GTID")
	}
	start()
	s.state.update(func(h *health) {
		if h.Pending == 0 {
			h.Blocked = ""
		}
	})
	s.state.ack(state.Position)
	w.wait = max(s.timeout(), time.Duration(v.IOTimeout)*time.Second)
	return s.drain(w, state.Position, mroonga)
}
func (s settings) receive(w wire, accepted *atomic.Bool, hello message) error {
	if len(hello.Key) != 64 {
		return errors.New("invalid stream key")
	}
	c, err := s.Sync.connect()
	if err != nil {
		return err
	}
	mroonga, err := supportsMroonga(c)
	if err != nil {
		c.Close()
		return err
	}
	s.state.update(func(h *health) { h.Mroonga = mroonga })
	pos, err := s.receivePosition(c, hello)
	c.Close()
	if err != nil {
		return err
	}
	if err = w.send(message{Kind: "state", Position: pos, Mroonga: mroonga}); err != nil {
		return err
	}
	if pos == "" {
		offer, err := w.expect("archive")
		if err != nil {
			return err
		}
		a := offer.Archive
		if a == nil || a.Key != hello.Key || a.Mroonga != mroonga || a.Size <= 0 || a.Size > s.Sync.MaxMB<<20 || len(a.Hash) != 64 {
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
		if err = w.send(message{Kind: "state", Position: pos, Mroonga: mroonga}); err != nil {
			return err
		}
	}
	db, err := s.Sync.connect()
	if err != nil {
		return err
	}
	defer db.Close()
	var saved checkpoint
	if err = readJSON(filepath.Join(s.NodeDir, "applied.json"), &saved); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err = s.checkPendingMroonga(hello.Key, pos); err != nil {
		return err
	}
	if mroonga && (!saved.Mroonga || saved.Stream != hello.Key) {
		if err = checkMroongaTables(db, hello); err != nil {
			return err
		}
	}
	hello.Mroonga = mroonga
	var count int
	var ddl bool
	w.wait = 3 * s.timeout()
	for {
		m, err := w.read(1 << 20)
		if err != nil {
			return err
		}
		switch m.Kind {
		case "ping":
		case "transaction":
			if m.Size < 4 || m.Size > (s.Sync.TxMB*2+1)<<20 {
				return errors.New("invalid transaction length")
			}
			raw := make([]byte, m.Size)
			if err = parts(w, raw, false); err != nil {
				return err
			}
			b, e := unpack(raw, s.Sync.TxMB)
			if e != nil {
				return e
			}
			if count == 0 && saved.Stream == hello.Key {
				g, e := binlogHead(db)
				if e != nil {
					return e
				}
				if g != saved.Local {
					saved.LocalDrift = true
				}
			}
			count++
			if b.SchemaChange != nil {
				ddl = true
				pos, err = s.migrate(db, hello.Key, pos, b)
			} else {
				mark := filepath.Join(s.NodeDir, "mroonga-pending.json")
				if len(b.Mroonga) != 0 {
					if !mroonga {
						return errors.New("unexpected Mroonga events on an unsupported receiver")
					}
					extra, e := mroongaStatements(b)
					if e != nil {
						return e
					}
					count += extra
					if e = writeJSON(mark, pendingMroonga{hello.Key, pos, b.GTID}); e != nil {
						return e
					}
				}
				pos, err = apply(db, hello.Key, pos, b, hello.Include)
				if err == nil && len(b.Mroonga) != 0 {
					err = os.Remove(mark)
				}
			}
			if err != nil {
				return fmt.Errorf("GTID %s: %w", b.GTID, err)
			}
			s.state.update(func(h *health) { h.Blocked = "" })
		default:
			return errors.New("unexpected sync message")
		}
		if m.Position != "" {
			s.state.update(func(h *health) { h.SourceGTID = m.Position })
		}
		s.state.ack(pos)
		if m.More {
			continue
		}
		if saved.Position != pos || saved.Stream != hello.Key {
			if err = s.saveApplied(db, hello, pos, &saved, count, ddl); err != nil {
				return err
			}
			count = 0
			ddl = false
		} else if m.Kind == "ping" {
			g, e := binlogHead(db)
			if e != nil {
				return e
			}
			if saved.Mroonga != mroonga {
				saved.Mroonga = mroonga
				if e = writeJSON(filepath.Join(s.NodeDir, "applied.json"), saved); e != nil {
					return e
				}
			}
			s.state.update(func(h *health) { h.LocalDrift = saved.LocalDrift || saved.Local != g })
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
	if err = space(path, s.Reserve+((a.Size-off)>>20)); err != nil {
		return err
	}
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
