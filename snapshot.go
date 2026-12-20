package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
)

// Empty selection includes every business schema. An empty table list means all tables in that schema.
type selection map[string][]string

func business(db string) bool {
	switch strings.ToLower(db) {
	case "information_schema", "performance_schema", "mysql", "sys", "_locsync":
		return false
	}
	return true
}
func (f selection) includes(db, table string) bool {
	if !business(db) {
		return false
	}
	if len(f) == 0 {
		return true
	}
	names, ok := f[db]
	if !ok {
		return false
	}
	if len(names) == 0 {
		return true
	}
	for _, name := range names {
		if name == table {
			return true
		}
	}
	return false
}

type syncConfig struct {
	QueueMB         int64                `json:"queue_mb,omitempty"`
	Window          int                  `json:"window_transactions,omitempty"`
	WindowMB        int64                `json:"window_mb,omitempty"`
	IOTimeout       int                  `json:"io_timeout_seconds,omitempty"`
	DDL             map[string]migration `json:"ddl,omitempty"`
	Socket          string               `json:"socket"`
	User            string               `json:"user"`
	Password        string               `json:"password"`
	Tool            string               `json:"tool"`
	ServerID        uint32               `json:"server_id"`
	Include         selection            `json:"include"`
	Retry           int                  `json:"retry_seconds"`
	SnapshotTimeout int                  `json:"snapshot_timeout_seconds"`
	MaxMB           int64                `json:"max_snapshot_mb"`
	TxMB            int64                `json:"max_transaction_mb"`
}

func (v *syncConfig) validate(role string) error {
	if !(filepath.IsAbs(v.Socket) || strings.HasPrefix(v.Socket, "/")) || !(filepath.IsAbs(v.Tool) || strings.HasPrefix(v.Tool, "/")) || v.User == "" || v.SnapshotTimeout < 1 || v.SnapshotTimeout > 604800 || v.MaxMB < 1 || v.MaxMB > 1<<24 || v.TxMB < 1 || v.TxMB > 512 {
		return errors.New("invalid sync settings: require absolute socket and tool, user, timeout and size limits")
	}
	if v.QueueMB == 0 {
		v.QueueMB = 2048
	}
	if v.Window == 0 {
		v.Window = 64
	}
	if v.WindowMB == 0 {
		v.WindowMB = 8
	}
	if v.IOTimeout == 0 {
		v.IOTimeout = 300
	}
	if v.QueueMB < 2*v.TxMB || v.QueueMB > 1<<24 || v.Window < 1 || v.Window > 4096 || v.WindowMB < 1 || v.WindowMB > 128 || v.IOTimeout < 1 || v.IOTimeout > 86400 {
		return errors.New("invalid sync queue, window or I/O timeout")
	}
	if role == "sender" && (v.ServerID == 0 || v.Retry < 1 || v.Retry > 3600 || v.Include == nil) {
		return errors.New("sender requires server_id, retry_seconds and include ({} for all business schemas)")
	}
	if role == "receiver" && v.Include != nil {
		return errors.New("configure include on sender only")
	}
	for db, tables := range v.Include {
		if !business(db) || db == "" || tables == nil {
			return fmt.Errorf("invalid schema %q or null table list", db)
		}
		for _, t := range tables {
			if t == "" {
				return errors.New("empty table name")
			}
		}
	}
	return nil
}
func (v *syncConfig) connect() (*client.Conn, error) {
	t := time.Duration(v.IOTimeout) * time.Second
	return client.ConnectWithContext(context.Background(), v.Socket, v.User, v.Password, "", t, func(c *client.Conn) error { c.ReadTimeout = t; c.WriteTimeout = t; return nil })
}
func query(c *client.Conn, sql string, args ...any) ([][]string, error) {
	r, err := c.Execute(sql, args...)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out [][]string
	for i := 0; i < r.RowNumber(); i++ {
		row := make([]string, r.ColumnNumber())
		for j := range row {
			row[j], err = r.GetString(i, j)
			// GetString can alias the driver buffer returned to the pool on Close.
			row[j] = strings.Clone(row[j])
			if err != nil {
				return nil, err
			}
		}
		out = append(out, row)
	}
	return out, nil
}
func execute(c *client.Conn, sql string, args ...any) error {
	res, err := c.Execute(sql, args...)
	if err == nil {
		res.Close()
	}
	return err
}

const schemas = "SCHEMA_NAME NOT IN ('mysql','sys','performance_schema','information_schema','_locsync')"

func (v *syncConfig) dumpArgs(c *client.Conn, mroonga bool) ([]string, error) {
	list, err := query(c, "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE "+schemas+" ORDER BY SCHEMA_NAME")
	if err != nil {
		return nil, err
	}
	found := map[string]bool{}
	var names []string
	for _, row := range list {
		db := row[0]
		if _, ok := v.Include[db]; len(v.Include) > 0 && !ok {
			continue
		}
		if strings.HasPrefix(db, "-") || strings.ContainsAny(db, ".\r\n") {
			return nil, fmt.Errorf("unsafe dump schema name %q", db)
		}
		names = append(names, db)
		found[db] = true
	}
	if len(names) == 0 {
		return nil, errors.New("no matching databases")
	}
	for db := range v.Include {
		if !found[db] {
			return nil, fmt.Errorf("unknown schema %q", db)
		}
	}
	args := []string{"--single-transaction", "--master-data=2", "--quick", "--hex-blob", "--default-character-set=utf8mb4", "--skip-add-drop-table", "--skip-add-locks", "--skip-lock-tables", "--triggers"}
	whole := true
	for _, tables := range v.Include {
		if len(tables) > 0 {
			whole = false
		}
	}
	if whole {
		args = append(args, "--routines", "--events")
	}
	tables, err := query(c, "SELECT TABLE_SCHEMA,TABLE_NAME,COALESCE(ENGINE,'VIEW') FROM information_schema.TABLES ORDER BY TABLE_SCHEMA,TABLE_NAME")
	if err != nil {
		return nil, err
	}
	seen := map[[2]string]bool{}
	for _, row := range tables {
		db, t, engine := row[0], row[1], row[2]
		if !found[db] {
			continue
		}
		if strings.ContainsAny(t, ".\r\n") {
			return nil, fmt.Errorf("unsafe table name %q", t)
		}
		if !v.Include.includes(db, t) {
			args = append(args, "--ignore-table="+db+"."+t)
			continue
		}
		seen[[2]string{db, t}] = true
		switch strings.ToLower(engine) {
		case "innodb", "view":
		case "mroonga":
			if !mroonga {
				args = append(args, "--ignore-table="+db+"."+t)
			}
		default:
			return nil, fmt.Errorf("unsupported nontransactional or unknown engine %s for %s.%s", engine, db, t)
		}
	}
	for db, tables := range v.Include {
		for _, t := range tables {
			if !seen[[2]string{db, t}] {
				return nil, fmt.Errorf("unknown table %s.%s", db, t)
			}
		}
	}
	sort.Strings(names)
	return append(append(args, "--databases"), names...), nil
}

// Use a private, short-lived option file. Never pass the password on the command line.
func (s settings) tool(ctx context.Context, in io.Reader, out io.Writer, args ...string) error {
	v := s.Sync
	f, err := os.CreateTemp(s.NodeDir, ".client-*.cnf")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	quote := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\t", "\\t")
	_, err = fmt.Fprintf(f, "[client]\nprotocol=SOCKET\nsocket=\"%s\"\nuser=\"%s\"\npassword=\"%s\"\n", quote.Replace(v.Socket), quote.Replace(v.User), quote.Replace(v.Password))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	cmd := exec.CommandContext(ctx, v.Tool, append([]string{"--defaults-file=" + f.Name()}, args...)...)
	cmd.Env = []string{}
	cmd.Stdin = in
	cmd.Stdout = out
	return cmd.Run()
}

type archive struct {
	Mroonga bool `json:",omitempty"`
	Key     string
	GTID    string
	Hash    string
	Size    int64
}
type dumpWriter struct {
	zip     *gzip.Writer
	tail    []byte
	file    *os.File
	limit   int64
	reserve int64
	checked int64
}

func (w *dumpWriter) Write(p []byte) (int, error) {
	if off, err := w.file.Seek(0, io.SeekCurrent); err != nil || off > w.limit {
		return 0, errors.New("snapshot size limit exceeded")
	}
	if w.reserve > 0 && w.checked <= 0 {
		if err := space(w.file.Name(), w.reserve); err != nil {
			return 0, err
		}
		w.checked = 4 << 20
	}
	w.checked -= int64(len(p))
	w.tail = append(w.tail, p...)
	if len(w.tail) > 2<<20 {
		w.tail = append(w.tail[:0], w.tail[len(w.tail)-(1<<20):]...)
	}
	return w.zip.Write(p)
}

var marker = regexp.MustCompile("(?im)^--[ \\t]+SET[ \\t]+(?:@@GLOBAL[.]|GLOBAL[ \\t]+)gtid_slave_pos[ \\t]*=[ \\t]*'([0-9,-]+)'[ \\t]*;")

func digest(f *os.File) (string, error) {
	if _, err := f.Seek(0, 0); err != nil {
		return "", err
	}
	h := sha256.New()
	_, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}
func (s settings) snapshot(key string, mroonga bool, tables [][2]string) (archive, error) {
	exports.Lock()
	defer exports.Unlock()
	var a archive
	path := filepath.Join(s.NodeDir, "snapshot.sql.gz")
	if data, err := os.ReadFile(path + ".json"); err == nil {
		if json.Unmarshal(data, &a) != nil || a.Key != key {
			return a, errors.New("snapshot identity mismatch")
		}
		if cached, err := os.Open(path); err == nil {
			h, e := digest(cached)
			cached.Close()
			if e != nil {
				return a, e
			}
			if h == a.Hash && a.Mroonga == mroonga && s.canResume(a.GTID) {
				return a, nil
			}
		}
	}
	c, err := s.Sync.connect()
	if err != nil {
		return a, err
	}
	defer c.Close()
	args, err := s.Sync.dumpArgs(c, mroonga)
	if err != nil {
		return a, err
	}
	// Mroonga has no transactional read view. Hold its selected tables
	// stable across the snapshot GTID and data export. Closing c releases them.
	if mroonga && len(tables) > 0 {
		var locks []string
		for _, t := range tables {
			locks = append(locks, quoteID(t[0])+"."+quoteID(t[1])+" READ")
		}
		if err = execute(c, "LOCK TABLES "+strings.Join(locks, ", ")); err != nil {
			return a, fmt.Errorf("Mroonga snapshot lock: %w", err)
		}
	}
	f, err := os.CreateTemp(s.NodeDir, ".snapshot-*")
	if err != nil {
		return a, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.Sync.SnapshotTimeout)*time.Second)
	defer cancel()
	w := &dumpWriter{zip: gzip.NewWriter(f), file: f, reserve: s.Reserve, limit: s.Sync.MaxMB << 20}
	if err = s.tool(ctx, nil, w, args...); err != nil {
		return a, fmt.Errorf("mariadb-dump: %w", err)
	}
	if mroonga && len(tables) > 0 {
		if err = execute(c, "UNLOCK TABLES"); err != nil {
			return a, fmt.Errorf("Mroonga snapshot lock lost: %w", err)
		}
	}
	if err = w.zip.Close(); err != nil {
		return a, err
	}
	matches := marker.FindAllSubmatch(w.tail, -1)
	if len(matches) != 1 {
		return a, errors.New("expected one commented MariaDB snapshot GTID in dump footer")
	}
	a = archive{Key: key, GTID: string(matches[0][1]), Mroonga: mroonga}
	if _, err = mysql.ParseMariadbGTIDSet(a.GTID); err != nil {
		return a, err
	}
	if a.Size, err = f.Seek(0, io.SeekCurrent); err != nil || a.Size > w.limit {
		return a, errors.New("snapshot size limit exceeded")
	}
	if a.Hash, err = digest(f); err != nil {
		return a, err
	}
	if err = f.Sync(); err != nil {
		return a, err
	}
	if err = f.Close(); err != nil {
		return a, err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return a, err
	}
	data, _ := json.Marshal(a)
	if err = os.WriteFile(path+".json.tmp", data, 0600); err != nil {
		return a, err
	}
	return a, os.Rename(path+".json.tmp", path+".json")
}
func verify(f *os.File, a archive) error {
	h, err := digest(f)
	if err != nil {
		return err
	}
	if !bytes.Equal([]byte(h), []byte(a.Hash)) {
		return errors.New("snapshot checksum mismatch")
	}
	if _, err = f.Seek(0, 0); err != nil {
		return err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	_, err = io.Copy(io.Discard, gz)
	return err
}
