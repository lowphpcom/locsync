package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Only role-specific values differ. Secrets, pairing and local paths stay on this node.
type reverseProfile struct {
	Exclusions
	TargetHost     string    `json:"target_host"`
	TargetPort     uint16    `json:"target_port"`
	SourcePort     uint16    `json:"source_port"`
	FilePort       uint16    `json:"file_source_port"`
	ListenHost     string    `json:"listen_host"`
	ListenPort     uint16    `json:"listen_port"`
	MaxConnections int       `json:"max_connections"`
	Tool           string    `json:"tool"`
	ServerID       uint32    `json:"server_id"`
	Include        selection `json:"include"`
	Retry          int       `json:"retry_seconds"`
}

// Always derive from the immutable generation-zero JSON, never from a previous swap.
func (s settings) atGeneration(g uint64) settings {
	if s.base != nil {
		s = *s.base
	}
	original := s
	s.base = &original
	s.Generation = g
	if g%2 == 0 {
		return s
	}
	p := s.Reverse
	if s.Role == "sender" {
		s.Role = "receiver"
	} else {
		s.Role = "sender"
	}
	s.TargetHost, s.TargetPort, s.SourcePort = p.TargetHost, p.TargetPort, p.SourcePort
	s.ListenHost, s.ListenPort, s.MaxConnections = p.ListenHost, p.ListenPort, p.MaxConnections
	v := *s.Sync
	v.Tool, v.ServerID, v.Include, v.Retry = p.Tool, p.ServerID, p.Include, p.Retry
	s.Sync = &v
	if s.Files != nil {
		f := *s.Files
		f.SourcePort, f.Exclusions = p.FilePort, p.Exclusions
		s.Files = &f
	}
	return s
}

func (s settings) serviceCommand(args ...string) (string, error) {
	out, err := exec.Command("/usr/bin/systemctl", append(args, s.Service)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("systemctl %s: %w: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func switchService(action, path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	s, err := readSettings(path)
	if err != nil {
		return err
	}
	if s.Reverse == nil {
		return errors.New("configure reverse in config.json first")
	}
	role := "receiver"
	s.emergency = action == "emergency-takeover"
	if action == "takeover" || s.emergency || action == "cancel-follow" {
		role = "sender"
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	unit, err := s.serviceCommand("show", "-p", "ExecStart", "--value")
	if err != nil {
		return err
	}
	if !strings.Contains(unit, "argv[]="+binary+" run "+path+" ;") {
		return errors.New("locsync.service must run this binary and config.json with absolute paths")
	}
	if s.Files != nil {
		mounts, err := s.serviceCommand("show", "-p", "BindPaths", "--value")
		if err != nil {
			return err
		}
		found := false
		for _, mount := range strings.Fields(mounts) {
			if strings.Split(mount, ":")[0] == s.Files.Root {
				found = true
			}
		}
		if !found {
			return errors.New("install the writable receiver files.conf for both roles and run systemctl daemon-reload first")
		}
	}
	_, rotation, err := directionTLS(s.NodeDir, s.PeerCert, s.Role == "receiver", s.TLS, false)
	if err != nil {
		return err
	}
	s.localIdentity = rotation.identity.Raw
	guard, err := bolt.Open(filepath.Join(s.NodeDir, "switch.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return fmt.Errorf("switch lock: %w", err)
	}
	defer guard.Close()
	if _, err = s.serviceCommand("stop"); err != nil {
		return err
	}
	active := s
	lock, err := active.openDirection(false)
	if err != nil {
		return fmt.Errorf("service stopped for inspection: %w", err)
	}
	if action == "cancel-follow" && active.Role == "receiver" {
		if active.Generation == 0 {
			lock.Close()
			_, _ = s.serviceCommand("start")
			return errors.New("no follow to cancel")
		}
		prior := s.atGeneration(active.Generation - 1)
		err = prior.sendProof("cancel")
		if err == nil {
			err = lock.Update(func(tx *bolt.Tx) error {
				raw, e := json.Marshal(directionState{prior.Generation, "sender", active.handoff})
				if e != nil {
					return e
				}
				return tx.Bucket([]byte("direction")).Put([]byte("active"), raw)
			})
		}
		if err != nil {
			lock.Close()
			_, _ = s.serviceCommand("start")
			return fmt.Errorf("cannot cancel; peer must still be the prior receiver and data must match: %w", err)
		}
	}
	lock.Close()
	if active.Role != role && action == "follow" {
		if err = active.sendProof("seal"); err != nil {
			_, restart := s.serviceCommand("start")
			return errors.Join(fmt.Errorf("handover rejected; previous direction retained: %w", err), restart)
		}
	}
	if active.Role != role && action == "rejoin" {
		if _, err = active.fileProof(false); err != nil {
			return fmt.Errorf("rejoin blocked: %w", err)
		}
	}
	db, changeErr := s.changeDirection(false, role)
	if changeErr != nil {
		_, restart := s.serviceCommand("start")
		return errors.Join(changeErr, restart)
	}
	if err = db.Close(); err != nil {
		return err
	}
	log.Printf("recorded role=%s generation=%d", s.Role, s.Generation)
	if _, err = s.serviceCommand("start"); err != nil {
		return err
	}
	deadline := time.Now().Add(time.Duration(s.Sync.SnapshotTimeout) * time.Second)
	var h health
	for time.Now().Before(deadline) {
		time.Sleep(300 * time.Millisecond)
		pid, err := s.serviceCommand("show", "-p", "MainPID", "--value")
		if err != nil {
			return err
		}
		if err = readJSON(filepath.Join(s.NodeDir, "status.json"), &h); err != nil || fmt.Sprint(h.PID) != pid || h.Generation != s.Generation || h.Role != s.Role {
			if _, e := s.serviceCommand("is-active"); e != nil {
				return e
			}
			continue
		}
		if action == "follow" && (h.Database == "listening" || h.Database == "connected") {
			log.Print("receiver listening; run takeover on standby")
			return nil
		}
		if s.emergency && h.Initialized {
			log.Print("emergency sender started; former primary must remain fenced until rejoin")
			return nil
		}
		if h.Database == "connected" && h.Blocked == "" && (s.Role == "sender" || equalPosition(h.AppliedGTID, h.SourceGTID)) && (s.Files == nil || h.Files == "committed") && h.CaptureError == "" && h.Pending == 0 {
			if s.Role == "sender" {
				return s.verifyPeer()
			}
			log.Print("rejoined; verify from sender before failback")
			return nil
		}
		if h.Blocked != "" {
			return errors.New(h.Blocked)
		}
		if h.Database != "starting" && h.Database != "listening" && h.Database != "connected" || h.CaptureError != "" || s.Files != nil && h.Files != "committed" && h.Files != "waiting" {
			return fmt.Errorf("not ready; preserve fencing, retry same action: database=%s files=%s capture=%s", h.Database, h.Files, h.CaptureError)
		}
	}
	return errors.New("handover timed out; inspect status and keep writers fenced")
}
