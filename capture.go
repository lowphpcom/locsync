package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	r "github.com/go-mysql-org/go-mysql/replication"
	bolt "go.etcd.io/bbolt"
)

type sourceConfig struct {
	mroonga  map[[2]string]bool
	selected selection
	Socket   string   `json:"socket"`
	Host     string   `json:"host"`
	Port     uint16   `json:"port"`
	User     string   `json:"user"`
	Password string   `json:"password"`
	Database string   `json:"database"`
	Exclude  []string `json:"exclude_tables"`
	ServerID uint32   `json:"server_id"`
	Start    string   `json:"start_gtid"`
	Journal  string   `json:"journal"`
	Timeout  int      `json:"timeout_seconds"`
	Retry    int      `json:"retry_seconds"`
	Limit    int64    `json:"journal_limit_mb"`
}

func readSource(path string) (sourceConfig, error) {
	var s sourceConfig
	if !strings.EqualFold(filepath.Ext(path), ".json") {
		return s, errors.New("source requires JSON")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if !json.Valid(data) {
		return s, errors.New("invalid JSON")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(&s); err != nil {
		return s, err
	}
	if s.Socket != "" {
		if s.Host != "" || s.Port != 0 || !filepath.IsAbs(s.Socket) {
			return s, errors.New("use absolute socket or host and port")
		}
	} else if s.Host == "" || s.Port == 0 {
		return s, errors.New("missing host and port")
	}
	if s.User == "" || s.Database == "" || s.ServerID == 0 || s.Start == "" || s.Journal == "" || s.Timeout < 2 || s.Timeout > 3600 || s.Retry < 1 || s.Retry > 3600 || s.Limit < 1 || s.Limit > 1048576 {
		return s, errors.New("invalid source settings")
	}
	if !filepath.IsAbs(s.Journal) {
		s.Journal = filepath.Join(filepath.Dir(path), s.Journal)
	}
	return s, nil
}

func (s sourceConfig) endpoint() string {
	if s.Socket != "" {
		return s.Socket
	}
	return net.JoinHostPort(s.Host, strconv.Itoa(int(s.Port)))
}

func (s sourceConfig) head(ctx context.Context) (string, error) {
	timeout := time.Duration(s.Timeout) * time.Second
	c, err := client.ConnectWithContext(ctx, s.endpoint(), s.User, s.Password, "", timeout, func(c *client.Conn) error { c.ReadTimeout = timeout; c.WriteTimeout = timeout; return nil })
	if err != nil {
		return "", err
	}
	defer c.Close()
	res, err := c.Execute("SELECT @@global.server_id,@@global.log_bin,@@global.binlog_format,@@global.binlog_row_image,@@global.gtid_binlog_pos")
	if err != nil {
		return "", err
	}
	defer res.Close()
	var fields [5]string
	for i := range fields {
		fields[i], err = res.GetString(0, i)
		if err != nil {
			return "", err
		}
	}
	if fields[0] == strconv.FormatUint(uint64(s.ServerID), 10) || fields[1] != "1" || fields[2] != "ROW" || fields[3] != "FULL" || fields[4] == "" {
		return "", errors.New("require distinct server_id, log_bin, ROW, FULL and nonempty GTID")
	}
	return strings.Clone(fields[4]), nil
}

var meta = []byte("meta")
var records = []byte("transactions")
var position = []byte("position")

func (s sourceConfig) initialize(db *bolt.DB, head string) (mysql.GTIDSet, error) {
	identity, _ := json.Marshal([]any{s.endpoint(), s.Database, s.Exclude})
	var pos mysql.GTIDSet
	err := db.Update(func(tx *bolt.Tx) error {
		m, err := tx.CreateBucketIfNotExists(meta)
		if err != nil {
			return err
		}
		if _, err = tx.CreateBucketIfNotExists(records); err != nil {
			return err
		}
		key := []byte("source")
		if m.Get(key) != nil && !bytes.Equal(m.Get(key), identity) {
			return errors.New("journal belongs to a different source or filter")
		}
		start := string(m.Get(position))
		if start == "" {
			start = s.Start
			if start == "latest" {
				start = head
			}
		}
		pos, err = mysql.ParseMariadbGTIDSet(start)
		if err != nil || pos.IsEmpty() {
			return errors.New("invalid GTID position")
		}
		end, err := mysql.ParseMariadbGTIDSet(head)
		if err != nil || !end.Contain(pos) {
			return fmt.Errorf("position %s outside current source %s", start, head)
		}
		if err = m.Put(key, identity); err != nil {
			return err
		}
		return m.Put(position, []byte(pos.String()))
	})
	return pos, err
}

type batch struct {
	SchemaChange *change `json:",omitempty"`
	// Event indices stay in the durable queue so an offline sender can
	// decide what to deliver after negotiating the receiver's engines.
	Mroonga []int `json:",omitempty"`
	CRC     bool  `json:",omitempty"`
	GTID    string
	Format  []byte
	Events  [][]byte
	Changes map[string]int
}

func (s sourceConfig) store(db *bolt.DB, b batch, pos mysql.GTIDSet) error {
	if err := pos.Update(b.GTID); err != nil {
		return err
	}
	var payload []byte
	var err error
	if len(b.Changes) > 0 {
		payload, err = json.Marshal(b)
		if err != nil {
			return err
		}
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if len(payload) > 0 {
			if tx.Size()+int64(len(payload)) > s.Limit<<20 {
				return errors.New("journal limit reached, increase journal_limit_mb")
			}
			bucket := tx.Bucket(records)
			seq, err := bucket.NextSequence()
			if err != nil {
				return err
			}
			if err = bucket.Put(binary.BigEndian.AppendUint64(nil, seq), payload); err != nil {
				return err
			}
		}
		return tx.Bucket(meta).Put(position, []byte(pos.String()))
	})
	if err == nil && len(payload) > 0 {
		log.Printf("committed %s %s %v", b.GTID, s.Database, b.Changes)
	}
	return err
}

func (s sourceConfig) included(t *r.TableMapEvent) bool {
	if s.selected != nil {
		return s.selected.includes(string(t.Schema), string(t.Table))
	}
	if string(t.Schema) != s.Database {
		return false
	}
	for _, name := range s.Exclude {
		if string(t.Table) == name {
			return false
		}
	}
	return true
}

func (s sourceConfig) appendEvent(b *batch, t *r.TableMapEvent, data []byte, crc bool) {
	if s.mroonga[[2]string{string(t.Schema), string(t.Table)}] {
		b.Mroonga = append(b.Mroonga, len(b.Events))
		b.CRC = crc
	}
	b.Events = append(b.Events, bytes.Clone(data))
}

func (s sourceConfig) stream(ctx context.Context, db *bolt.DB, once bool) error {
	head, err := s.head(ctx)
	if err != nil {
		return err
	}
	pos, err := s.initialize(db, head)
	if err != nil {
		return err
	}
	return s.consume(ctx, pos, head, once, func(b batch) error { return s.store(db, b, pos) })
}
func (s sourceConfig) consume(ctx context.Context, pos mysql.GTIDSet, head string, once bool, commit func(batch) error) error {
	end, _ := mysql.ParseMariadbGTIDSet(head)
	log.Printf("source %s filter=%s resume=%s head=%s", s.endpoint(), s.Database, pos, head)
	timeout := time.Duration(s.Timeout) * time.Second
	host := s.Host
	if s.Socket != "" {
		host = s.Socket
	}
	syncer := r.NewBinlogSyncer(r.BinlogSyncerConfig{
		Flavor: "mariadb", ServerID: s.ServerID, Host: host, Port: s.Port, User: s.User, Password: s.Password,
		DisableRetrySync: true, VerifyChecksum: true, HeartbeatPeriod: timeout / 3, ReadTimeout: timeout, EventCacheCount: 32,
	})
	defer syncer.Close()
	stream, err := syncer.StartSyncGTID(pos)
	if err != nil {
		return err
	}
	var format []byte
	var b batch
	var size int64
	var statement int
	var crc, standalone, ddl bool
	lastBeat := time.Now()
	for {
		if once && pos.Contain(end) {
			return nil
		}
		if s.selected != nil && time.Since(lastBeat) > timeout/3 {
			if err := commit(batch{}); err != nil {
				return err
			}
			lastBeat = time.Now()
		}
		waitCtx, stop := context.WithTimeout(ctx, timeout/3)
		ev, err := stream.GetEvent(waitCtx)
		stop()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return err
		}
		finished := false
		switch e := ev.Event.(type) {
		case *r.FormatDescriptionEvent:
			format = bytes.Clone(ev.RawData)
			crc = e.ChecksumAlgorithm == r.BINLOG_CHECKSUM_ALG_CRC32
		case *r.MariadbGTIDEvent:
			if b.GTID != "" || len(format) == 0 {
				return errors.New("incomplete transaction or missing format")
			}
			standalone = e.IsStandalone()
			ddl = e.IsDDL()
			if (ddl || standalone) && s.selected == nil {
				return fmt.Errorf("DDL or standalone GTID %s requires review", e.GTID.String())
			}
			if prev := pos.(*mysql.MariadbGTIDSet).Sets[e.GTID.DomainID]; prev != nil && prev.SequenceNumber >= e.GTID.SequenceNumber {
				return errors.New("out-of-order GTID")
			}
			b = batch{GTID: e.GTID.String(), Format: format, Changes: map[string]int{}}
			size = 0
			statement = 0
		case *r.TableMapEvent:
			if b.GTID == "" {
				return errors.New("table map outside transaction")
			}
			if s.included(e) {
				s.appendEvent(&b, e, ev.RawData, crc)
				size += int64(len(ev.RawData))
			}
		case *r.RowsEvent:
			if b.GTID == "" || e.Table == nil {
				return errors.New("rows without GTID or table")
			}
			if standalone && s.included(e.Table) && !s.mroonga[[2]string{string(e.Table.Schema), string(e.Table.Table)}] {
				return errors.New("standalone change in a subscribed table")
			}
			if !s.included(e.Table) {
				if e.Flags&r.RowsEventStmtEndFlag != 0 && len(b.Events) > statement {
					if err := closeStatement(&b, statement, crc); err != nil {
						return err
					}
					statement = len(b.Events)
				}
				if standalone && e.Flags&r.RowsEventStmtEndFlag != 0 {
					if err = commit(b); err != nil {
						return err
					}
					b = batch{}
					standalone = false
				}
				continue
			}
			n := len(e.Rows)
			switch e.Type() {
			case r.EnumRowsEventTypeUpdate:
				if n%2 != 0 {
					return errors.New("incomplete UPDATE")
				}
				n /= 2
			case r.EnumRowsEventTypeInsert, r.EnumRowsEventTypeDelete:
			default:
				return errors.New("unsupported row event")
			}
			for _, skip := range e.SkippedColumns {
				if len(skip) > 0 {
					return errors.New("incomplete row image")
				}
			}
			b.Changes[string(e.Table.Schema)+"."+string(e.Table.Table)+"."+e.Type().String()] += n
			s.appendEvent(&b, e.Table, ev.RawData, crc)
			size += int64(len(ev.RawData))
			if e.Flags&r.RowsEventStmtEndFlag != 0 {
				statement = len(b.Events)
				if standalone {
					finished = true
				}
			}
		case *r.XIDEvent:
			finished = true
		case *r.QueryEvent:
			if ddl && b.GTID != "" && len(b.Events) == 0 {
				b.SchemaChange = identify(e.Schema, e.Query)
				finished = true
				ddl = false
				break
			}
			switch strings.ToUpper(strings.TrimSpace(string(e.Query))) {
			case "BEGIN":
			case "COMMIT":
				finished = true
			default:
				return fmt.Errorf("unsupported query at %s", b.GTID)
			}
		default:
			switch ev.Header.EventType {
			case r.ROTATE_EVENT, r.MARIADB_GTID_LIST_EVENT, r.MARIADB_BINLOG_CHECKPOINT_EVENT, r.MARIADB_ANNOTATE_ROWS_EVENT, r.HEARTBEAT_EVENT, r.STOP_EVENT:
			default:
				return fmt.Errorf("unsupported event %s", ev.Header.EventType)
			}
		}
		if size > s.Limit<<20 {
			return errors.New("transaction exceeds journal limit")
		}
		if finished {
			if statement != len(b.Events) {
				return errors.New("unfinished row statement")
			}
			if b.GTID == "" {
				return errors.New("commit without GTID")
			}
			if err = commit(b); err != nil {
				return err
			}
			b = batch{}
		}
	}
}

func capture(action, path string) error {
	s, err := readSource(path)
	if err != nil {
		return err
	}
	opts := &bolt.Options{Timeout: time.Second, ReadOnly: action == "status"}
	db, err := bolt.Open(s.Journal, 0600, opts)
	if err != nil {
		return err
	}
	defer db.Close()
	if action == "status" {
		return db.View(func(tx *bolt.Tx) error {
			m, q := tx.Bucket(meta), tx.Bucket(records)
			if m == nil || q == nil {
				return errors.New("journal not initialized")
			}
			log.Printf("position=%s captured=%d bytes=%d", m.Get(position), q.Sequence(), tx.Size())
			return nil
		})
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	for {
		err = s.stream(ctx, db, action == "catchup")
		if ctx.Err() != nil {
			return nil
		}
		if action == "catchup" {
			return err
		}
		log.Printf("capture paused: %v; retry in %ds", err, s.Retry)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(s.Retry) * time.Second):
		}
	}
}
