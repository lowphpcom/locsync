package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	r "github.com/go-mysql-org/go-mysql/replication"
	bolt "go.etcd.io/bbolt"
)

type spool struct {
	mu    sync.Mutex
	db    *bolt.DB
	ready chan struct{}
	wake  chan struct{}
	state *monitor
}
type watermark struct {
	Stream, Base, Read string
	Bytes, Count       int64
}

var cursorKey = []byte("cursor")

func (s settings) openSpool() (*spool, error) {
	db, err := bolt.Open(filepath.Join(s.NodeDir, "outbox.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	q := &spool{db: db, ready: make(chan struct{}, 1), wake: make(chan struct{}, 1), state: s.state}
	id := generationKey(s.localIdentity, s.Sync, s.Generation)
	err = q.edit(func(b *bolt.Bucket, m *watermark) error {
		if m.Stream != id {
			if m.Count > 0 {
				return errors.New("pending queue belongs to another stream")
			}
			*m = watermark{Stream: id}
			var prepared string
			e := readJSON(filepath.Join(s.NodeDir, "prepared-stream.json"), &prepared)
			if e != nil && !os.IsNotExist(e) {
				return e
			}
			if s.handoff != nil && prepared == id {
				m.Base = s.handoff.Start
				m.Read = m.Base
			}
		}
		if m.Read != "" {
			signalQueue(q.ready)
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return q, nil
}

// A failed sender may have lost its final ACK. The new sender has now
// proved that it applied exactly the former primary's head.
func (s settings) reconcileLastACK(h *handoff) error {
	path := filepath.Join(s.NodeDir, "outbox.db")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return err
	}
	defer db.Close()
	q := spool{db: db}
	m, err := q.mark()
	if err != nil {
		return err
	}
	if m.Count == 0 {
		return nil
	}
	if m.Stream != h.PreviousStream || !equalPosition(m.Read, h.PreviousEnd) {
		return errors.New("former outbox does not match applied end")
	}
	return q.confirm(h.PreviousEnd)
}
func signalQueue(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
func (q *spool) edit(fn func(*bolt.Bucket, *watermark) error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	var m watermark
	err := q.db.Update(func(tx *bolt.Tx) error {
		bucket, e := tx.CreateBucketIfNotExists(meta)
		if e != nil {
			return e
		}
		if p := bucket.Get(cursorKey); p != nil {
			if e = json.Unmarshal(p, &m); e != nil {
				return e
			}
		}
		b, e := tx.CreateBucketIfNotExists(records)
		if e != nil {
			return e
		}
		if e = fn(b, &m); e != nil {
			return e
		}
		data, e := json.Marshal(m)
		if e != nil {
			return e
		}
		return bucket.Put(cursorKey, data)
	})
	if err == nil {
		q.state.update(func(h *health) { h.Pending = m.Count; h.QueueBytes = m.Bytes; h.ReadGTID = m.Read })
	}
	return err
}
func (q *spool) mark() (watermark, error) {
	var m watermark
	err := q.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(meta)
		if bucket == nil {
			return errors.New("missing outbox metadata")
		}
		return json.Unmarshal(bucket.Get(cursorKey), &m)
	})
	return m, err
}

// Confirm only exact, contiguous commit boundaries. A lost ACK can cover a prefix of a window.
func (q *spool) confirm(pos string) error {
	if !validPosition(pos) {
		return errors.New("empty queue acknowledgement")
	}
	err := q.edit(func(b *bolt.Bucket, m *watermark) error {
		if m.Read == "" {
			m.Base = pos
			m.Read = pos
			return nil
		}
		if equalPosition(m.Base, pos) {
			return nil
		}
		for {
			k, v := b.Cursor().First()
			if k == nil {
				return fmt.Errorf("unrecognized receiver checkpoint %s (queue starts at %s)", pos, m.Base)
			}
			p, _, ok := bytes.Cut(v, []byte{'\n'})
			if !ok {
				return errors.New("corrupt outbox")
			}
			m.Bytes -= int64(len(v))
			m.Count--
			m.Base = string(p)
			if e := b.Delete(k); e != nil {
				return e
			}
			if equalPosition(m.Base, pos) {
				return nil
			}
		}
	})
	if err == nil {
		signalQueue(q.ready)
	}
	return err
}
func (s settings) enqueue(pos mysql.GTIDSet, b batch) error {
	if b.GTID == "" {
		s.state.update(func(h *health) { h.CaptureError = "" })
		return nil
	}
	if err := pos.Update(b.GTID); err != nil {
		return err
	}
	raw, err := pack(b, s.Sync.TxMB)
	if err != nil {
		return err
	}
	value := append([]byte(pos.String()+"\n"), raw...)
	if err = space(s.out.db.Path(), s.Reserve+int64(len(value)>>20)); err != nil {
		return err
	}
	err = s.out.edit(func(bucket *bolt.Bucket, m *watermark) error {
		if m.Bytes+int64(len(value)) > s.Sync.QueueMB<<20 {
			return errors.New("outbox full, retaining resume point")
		}
		seq, e := bucket.NextSequence()
		if e != nil {
			return e
		}
		m.Read = pos.String()
		m.Bytes += int64(len(value))
		m.Count++
		return bucket.Put(binary.BigEndian.AppendUint64(nil, seq), value)
	})
	if err == nil {
		signalQueue(s.out.wake)
		s.state.update(func(h *health) { h.CaptureError = "" })
	}
	return err
}
func (s settings) source() sourceConfig {
	v := s.Sync
	return sourceConfig{Socket: v.Socket, User: v.User, Password: v.Password, ServerID: v.ServerID, Timeout: s.TimeoutSeconds, Limit: v.TxMB, selected: v.Include, Database: "subscription"}
}

var schemaRefresh = errors.New("schema changed")

func (s settings) captureLoop() {
	<-s.out.ready
	for {
		err := s.captureOnce()
		if errors.Is(err, schemaRefresh) {
			continue
		}
		s.state.update(func(h *health) { h.CaptureError = fmt.Sprint(err) })
		log.Printf("capture paused: %v", err)
		time.Sleep(time.Duration(s.Sync.Retry) * time.Second)
	}
}
func (s settings) captureOnce() error {
	mark, err := s.out.mark()
	if err != nil {
		return err
	}
	source := s.source()
	ctx := context.Background()
	head, err := source.head(ctx)
	if err != nil {
		return err
	}
	pos, err := mysql.ParseMariadbGTIDSet(mark.Read)
	if err != nil {
		return err
	}
	end, err := mysql.ParseMariadbGTIDSet(head)
	if err != nil || !end.Contain(pos) {
		return errors.New("outbox outside source history")
	}
	db, err := s.Sync.connect()
	if err != nil {
		return err
	}
	tables, err := mroongaTables(db, s.Sync.Include)
	db.Close()
	if err != nil {
		return err
	}
	source.mroonga = map[[2]string]bool{}
	for _, t := range tables {
		source.mroonga[t] = true
	}
	return source.consume(ctx, pos, head, false, func(b batch) error {
		if err := s.enqueue(pos, b); err != nil {
			return err
		}
		if b.SchemaChange != nil {
			return schemaRefresh
		}
		return nil
	})
}
func (s settings) drain(w wire, position string, mroonga bool) error {
	var sampled time.Time
	for {
		var window [][]byte
		var size int64
		err := s.out.db.View(func(tx *bolt.Tx) error {
			c := tx.Bucket(records).Cursor()
			for k, v := c.First(); k != nil; k, v = c.Next() {
				if len(window) >= s.Sync.Window || len(window) > 0 && size+int64(len(v)) > s.Sync.WindowMB<<20 {
					break
				}
				window = append(window, bytes.Clone(v))
				size += int64(len(v))
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(window) == 0 {
			select {
			case <-s.out.wake:
				continue
			case <-time.After(min(s.timeout()/3, 5*time.Second)):
			}
		}
		// A busy stream may never send an idle heartbeat. Carry a sampled
		// source head on the last transaction without polling for every row.
		var head string
		if len(window) == 0 || time.Since(sampled) >= 2*time.Second {
			head, err = s.source().head(context.Background())
			if err != nil {
				return err
			}
			sampled = time.Now()
			s.state.update(func(h *health) { h.SourceGTID = head })
		}
		if len(window) == 0 {
			if err = w.send(message{Kind: "ping", Position: head}); err != nil {
				return err
			}
		}
		for i, v := range window {
			p, raw, ok := bytes.Cut(v, []byte{'\n'})
			if !ok {
				return errors.New("corrupt queue")
			}
			position = string(p)
			if !mroonga {
				raw, err = withoutMroonga(raw, s.Sync.TxMB)
				if err != nil {
					return err
				}
			}
			frame := message{Kind: "transaction", Size: int64(len(raw)), More: i+1 < len(window)}
			if !frame.More {
				frame.Position = head
			}
			if err = w.send(frame); err != nil {
				return err
			}
			if err = parts(w, raw, true); err != nil {
				return err
			}
		}
		ack, err := w.expect("ack")
		if err != nil {
			return err
		}
		if !equalPosition(position, ack.Position) {
			return errors.New("unexpected cumulative ACK")
		}
		if len(window) > 0 {
			if err = s.out.confirm(position); err != nil {
				return err
			}
			s.state.update(func(h *health) { h.Blocked = "" })
			log.Printf("replicated %s (%d transactions)", position, len(window))
		}
		s.state.ack(position)
	}
}

// The queue and the wire share a bounded binary event format. Do not JSON/base64
// encode row images or release a partially read transaction to the SQL layer.
func pack(b batch, mb int64) ([]byte, error) {
	events := b.Events
	b.Events = nil
	b.Changes = nil
	header, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	if len(header) > 1<<20 {
		return nil, errors.New("oversized transaction header")
	}
	size := 4 + len(header)
	for _, p := range events {
		size += 4 + len(p)
	}
	if int64(size) > (mb*2+1)<<20 {
		return nil, errors.New("oversized event packet")
	}
	raw := make([]byte, 0, size)
	for _, p := range append([][]byte{header}, events...) {
		raw = binary.BigEndian.AppendUint32(raw, uint32(len(p)))
		raw = append(raw, p...)
	}
	return raw, nil
}
func unpack(raw []byte, mb int64) (batch, error) {
	var b batch
	var total int64
	for i := 0; ; i++ {
		if len(raw) < 4 {
			return b, io.ErrUnexpectedEOF
		}
		n := int(binary.BigEndian.Uint32(raw))
		raw = raw[4:]
		if n <= 0 || n > len(raw) {
			return b, errors.New("bad event size")
		}
		if i == 0 {
			if n > 1<<20 {
				return b, errors.New("header too large")
			}
			if err := json.Unmarshal(raw[:n], &b); err != nil {
				return b, err
			}
			if len(b.Events) > 0 {
				return b, errors.New("invalid event header")
			}
		} else {
			total += int64(n)
			if n < 19 || total > mb<<20 {
				return b, errors.New("transaction over configured limit")
			}
			b.Events = append(b.Events, raw[:n:n])
		}
		raw = raw[n:]
		if len(raw) == 0 {
			return b, nil
		}
	}
}
func parts(w wire, raw []byte, send bool) error {
	for len(raw) > 0 {
		n := min(len(raw), 1<<20)
		var err error
		if send {
			w.SetWriteDeadline(time.Now().Add(w.wait))
			_, err = w.Write(raw[:n])
		} else {
			w.SetReadDeadline(time.Now().Add(w.wait))
			_, err = io.ReadFull(w, raw[:n])
		}
		if err != nil {
			return err
		}
		raw = raw[n:]
	}
	return nil
}

// Probe a cached dump before importing it into a still-empty target.
func (s settings) canResume(gtid string) bool {
	pos, err := mysql.ParseMariadbGTIDSet(gtid)
	if err != nil || pos.IsEmpty() {
		return false
	}
	cfg := s.source()
	head, err := cfg.head(context.Background())
	if err != nil {
		return false
	}
	if equalPosition(head, gtid) {
		return true
	}
	stream := r.NewBinlogSyncer(r.BinlogSyncerConfig{Flavor: "mariadb", ServerID: cfg.ServerID, Host: cfg.Socket, User: cfg.User, Password: cfg.Password, DisableRetrySync: true, ReadTimeout: s.timeout(), EventCacheCount: 1})
	defer stream.Close()
	events, err := stream.StartSyncGTID(pos)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout())
	defer cancel()
	for {
		e, err := events.GetEvent(ctx)
		if err != nil {
			return false
		}
		if _, ok := e.Event.(*r.MariadbGTIDEvent); ok {
			return true
		}
	}
}
