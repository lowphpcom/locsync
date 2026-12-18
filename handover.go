package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	bolt "go.etcd.io/bbolt"
)

// The two GTID positions belong to different MariaDB histories. Never use
// the last applied upstream GTID as the start of the new sender's binlog.
type handoff struct {
	Generation     uint64
	PreviousStream string
	PreviousEnd    string
	Stream         string
	Start          string
}

type directionState struct {
	Generation uint64
	Role       string
	Handoff    *handoff
}

func (s settings) channel(base string) string {
	if s.Generation == 0 {
		return base
	}
	return fmt.Sprintf("%s/g%d", base, s.Generation)
}

func generationKey(identity []byte, v *syncConfig, g uint64) string {
	base := streamKey(identity, v)
	if g == 0 {
		return base
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s/g%d", base, g))))
}

func validPosition(p string) bool {
	set, err := mysql.ParseMariadbGTIDSet(p)
	return err == nil && !set.IsEmpty()
}

func equalPosition(left, right string) bool {
	a, err := mysql.ParseMariadbGTIDSet(left)
	if err != nil || a.IsEmpty() {
		return false
	}
	b, err := mysql.ParseMariadbGTIDSet(right)
	return err == nil && a.String() == b.String()
}

func (s settings) prepareHandoff() (*handoff, error) {
	v := s.Sync
	source := sourceConfig{Socket: v.Socket, User: v.User, Password: v.Password, ServerID: v.ServerID, Timeout: s.TimeoutSeconds}
	if _, err := source.head(context.Background()); err != nil {
		return nil, err
	}
	c, err := v.connect()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	rows, err := query(c, "SELECT stream_id,gtid,@@global.gtid_binlog_pos FROM _locsync.progress WHERE id=1")
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 || len(rows[0][0]) != 64 || !validPosition(rows[0][1]) || !validPosition(rows[0][2]) {
		return nil, errors.New("promotion requires a completed replica and a nonempty local binlog")
	}
	row := rows[0]
	h := &handoff{s.Generation, row[0], row[1], generationKey(s.localIdentity, v, s.Generation), row[2]}
	if err = s.checkPromotion(h); err != nil {
		return nil, err
	}
	if err = writeJSON(filepath.Join(s.NodeDir, "prepared-stream.json"), h.Stream); err != nil {
		return nil, err
	}
	return h, nil
}

// Hold the database lock for the process lifetime. A second process using
// this node directory cannot promote an online receiver or run a stale role.
func (s *settings) openDirection(promote bool) (*bolt.DB, error) {
	return s.changeDirection(promote, "")
}

func (s *settings) changeDirection(promote bool, requested string) (*bolt.DB, error) {
	db, err := bolt.Open(filepath.Join(s.NodeDir, "direction.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("open direction state (stop the running node first): %w", err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte("direction"))
		if err != nil {
			return err
		}
		key := []byte("active")
		var last directionState
		if raw := bucket.Get(key); raw != nil {
			if err = json.Unmarshal(raw, &last); err != nil {
				return err
			}
		}
		if s.Reverse != nil {
			next := s.atGeneration(last.Generation)
			if last.Role != "" && next.Role != last.Role {
				return errors.New("base role conflicts with local history")
			}
			if requested != "" && last.Role == "" {
				return errors.New("start the initial replication before switching")
			}
			if requested != "" && requested != next.Role {
				if last.Generation == ^uint64(0) {
					return errors.New("generation exhausted")
				}
				next = s.atGeneration(last.Generation + 1)
				promote = next.Role == "sender"
			}
			*s = next
		}
		if s.Generation < last.Generation || s.Generation-last.Generation > 1 {
			return fmt.Errorf("invalid generation %d, last local generation is %d", s.Generation, last.Generation)
		}
		if s.Generation == last.Generation {
			if last.Role != "" && s.Role != last.Role {
				return errors.New("role change requires a new generation")
			}
			if promote {
				return errors.New("already promoted; run with the recorded generation")
			}
			s.handoff = last.Handoff
			if s.Generation > 0 && s.Role == "sender" && (s.handoff == nil || s.handoff.Generation != s.Generation || s.handoff.Stream != generationKey(s.localIdentity, s.Sync, s.Generation)) {
				return errors.New("missing or mismatched promotion checkpoint")
			}
			if last.Role != "" {
				return nil
			}
		} else {
			if s.Role == last.Role {
				return errors.New("next generation must reverse the roles")
			}
			if s.Role == "receiver" {
				// Retain the previous promotion to verify this node's old progress row.
				s.handoff = last.Handoff
			}
			if s.Role == "sender" {
				if !promote {
					return errors.New("run promote with the new sender configuration before allowing writes")
				}
				s.handoff, err = s.prepareHandoff()
				if err != nil {
					return err
				}
				if last.Handoff != nil && last.Handoff.PreviousStream == s.handoff.PreviousStream {
					return errors.New("previous handover has not completed")
				}
			}
		}
		raw, err := json.Marshal(directionState{s.Generation, s.Role, s.handoff})
		if err != nil {
			return err
		}
		return bucket.Put(key, raw)
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	if promote {
		log.Printf("prepared generation %d: previous applied GTID=%s, new source start=%s", s.Generation, s.handoff.PreviousEnd, s.handoff.Start)
	}
	return db, nil
}

func (s settings) checkHandoff(hello message, head string) error {
	h := hello.Handoff
	if h == nil || s.Generation == 0 || h.Generation != s.Generation || h.Stream != hello.Key || hello.Include == nil {
		return errors.New("missing or mismatched handover")
	}
	prior := &syncConfig{Socket: s.Sync.Socket, Include: hello.Include}
	if h.PreviousStream != generationKey(s.localIdentity, prior, s.Generation-1) {
		return errors.New("previous sender, generation, socket or database selection does not match")
	}
	if !equalPosition(h.PreviousEnd, head) {
		return fmt.Errorf("handover stopped: former primary GTID %s differs from applied %s; reconcile offline", head, h.PreviousEnd)
	}
	if !validPosition(h.Start) {
		return errors.New("invalid promotion start GTID")
	}
	return nil
}

func (s settings) receivePosition(c *client.Conn, hello message) (string, error) {
	if s.Generation == 0 {
		if hello.Handoff != nil {
			return "", errors.New("unexpected handover")
		}
		return current(c, hello.Key)
	}
	h := hello.Handoff
	if h == nil || h.Generation != s.Generation || h.Stream != hello.Key {
		return "", errors.New("wrong handover generation")
	}
	exists, err := query(c, "SELECT 1 FROM information_schema.TABLES WHERE TABLE_SCHEMA='_locsync' AND TABLE_NAME='progress'")
	if err != nil {
		return "", err
	}
	var old [][]string
	if len(exists) > 0 {
		old, err = query(c, "SELECT stream_id,gtid FROM _locsync.progress WHERE id=1")
		if err != nil {
			return "", err
		}
		if len(old) > 0 {
			if old[0][1] == "" {
				return "", errors.New("incomplete import blocks handover")
			}
			if old[0][0] == hello.Key {
				return old[0][1], nil
			}
			if s.Generation == 1 {
				return "", errors.New("unexpected existing replication stream")
			}
		}
	}
	head, err := query(c, "SELECT @@global.gtid_binlog_pos")
	if err != nil {
		return "", err
	}
	if err = s.checkHandoff(hello, head[0][0]); err != nil {
		return "", err
	}
	if s.Generation > 1 {
		prior := s.handoff
		if prior == nil || prior.Generation != s.Generation-1 || prior.Stream != h.PreviousStream || len(old) != 1 ||
			old[0][0] != prior.PreviousStream || !equalPosition(old[0][1], prior.PreviousEnd) {
			return "", errors.New("prior receiver checkpoint missing or changed")
		}
	}
	if err = s.reconcileLastACK(h); err != nil {
		return "", err
	}
	if len(exists) == 0 {
		if err = execute(c, "CREATE DATABASE IF NOT EXISTS _locsync"); err != nil {
			return "", err
		}
		if err = execute(c, progressDDL); err != nil {
			return "", err
		}
	}
	if len(old) == 0 {
		err = execute(c, "INSERT INTO _locsync.progress VALUES (1,?,?)", hello.Key, h.Start)
	} else {
		res, e := c.Execute("UPDATE _locsync.progress SET stream_id=?,gtid=? WHERE id=1 AND stream_id=? AND gtid=?", hello.Key, h.Start, old[0][0], old[0][1])
		if e != nil {
			return "", e
		}
		defer res.Close()
		if res.AffectedRows != 1 {
			return "", errors.New("receiver progress changed during handover")
		}
	}
	if err != nil {
		return "", err
	}
	log.Printf("accepted generation %d at new sender GTID %s", s.Generation, h.Start)
	return h.Start, nil
}
