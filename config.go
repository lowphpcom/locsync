package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type fileConfig struct {
	MaxDelete int    `json:"max_delete_count,omitempty"`
	Percent   int    `json:"max_delete_percent,omitempty"`
	Approve   string `json:"approve_deletions,omitempty"`
	RootID    string `json:"approve_root,omitempty"`
	Exclusions
	SourcePort uint16 `json:"source_port,omitempty"`
	Root       string `json:"root"`
	Debounce   int    `json:"debounce_ms"`
	Rescan     int    `json:"rescan_seconds"`
	Delete     bool   `json:"delete_managed"`
}

const fileProtocol = "locsync/files/3"

type settings struct {
	base          *settings
	emergency     bool
	configPath    string
	state         *monitor
	out           *spool
	Service       string          `json:"service,omitempty"`
	Reserve       int64           `json:"min_free_mb,omitempty"`
	Backup        *backupConfig   `json:"backup,omitempty"`
	Reverse       *reverseProfile `json:"reverse,omitempty"`
	Generation    uint64          `json:"generation"`
	handoff       *handoff
	localIdentity []byte
	backupWake    chan struct{}
	backupPeer    [sha256.Size]byte

	TLS            certificatePolicy `json:"tls"`
	Files          *fileConfig       `json:"files"`
	Sync           *syncConfig       `json:"sync"`
	Role           string            `json:"role"`
	NodeDir        string            `json:"node_dir"`
	PeerCert       string            `json:"peer_cert"`
	TargetHost     string            `json:"target_host"`
	TargetPort     uint16            `json:"target_port"`
	SourcePort     uint16            `json:"source_port"`
	ListenHost     string            `json:"listen_host"`
	ListenPort     uint16            `json:"listen_port"`
	MaxConnections int               `json:"max_connections"`
	TimeoutSeconds int               `json:"timeout_seconds"`
}

func readSettings(path string) (settings, error) {
	s := settings{configPath: path, TLS: defaultPolicy()}
	if !strings.EqualFold(filepath.Ext(path), ".json") {
		return s, errors.New("expected .json configuration")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	d := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})))
	d.DisallowUnknownFields()
	if err = d.Decode(&s); err != nil {
		return s, err
	}
	if !json.Valid(bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})) {
		return s, errors.New("invalid JSON")
	}
	if err := s.TLS.validate(); err != nil {
		return s, err
	}
	if s.NodeDir == "" || s.PeerCert == "" || s.TimeoutSeconds < 1 || s.TimeoutSeconds > 3600 {
		return s, errors.New("require node_dir, peer_cert and timeout_seconds (1..3600)")
	}
	for _, p := range []*string{&s.NodeDir, &s.PeerCert} {
		if !filepath.IsAbs(*p) {
			*p = filepath.Join(filepath.Dir(path), *p)
		}
	}
	if s.Service == "" {
		s.Service = "locsync.service"
	}
	if !unitName.MatchString(s.Service) || s.Reserve < 0 || s.Reserve > 1<<24 {
		return s, errors.New("invalid service or min_free_mb")
	}
	if s.Reserve == 0 {
		s.Reserve = 256
	}
	if s.Files != nil {
		if err := s.isolate(path); err != nil {
			return s, err
		}
	}
	if s.Backup != nil {
		if s.Backup.Dir == "" {
			s.Backup.Dir = defaultBackupDir
		} else if trimmed := strings.TrimRight(s.Backup.Dir, "/"); trimmed != "" {
			s.Backup.Dir = trimmed
		}
		if err := s.Backup.validate(); err != nil {
			return s, err
		}
		if s.Backup.Enabled && s.Sync == nil {
			return s, errors.New("backup requires sync")
		}
		if s.Backup.Enabled {
			if err := s.checkBackupDir(); err != nil {
				return s, err
			}
		}
	}
	if s.Reverse != nil {
		if s.Generation != 0 || s.Sync == nil {
			return s, errors.New("reverse requires generation zero as the base and sync enabled")
		}
		if err := s.atGeneration(1).validateRole(); err != nil {
			return s, errors.New("invalid reverse profile: " + err.Error())
		}
	}
	err = s.validateRole()
	return s, err
}

func (s settings) validateRole() error {
	switch s.Role {
	case "sender":
		if s.TargetHost == "" || s.TargetPort == 0 || s.ListenHost != "" || s.ListenPort != 0 || s.MaxConnections != 0 {
			return errors.New("invalid sender settings")
		}
	case "receiver":
		if s.ListenHost == "" || s.ListenPort == 0 || s.MaxConnections < 1 || s.MaxConnections > 65535 || s.TargetHost != "" || s.TargetPort != 0 || s.SourcePort != 0 {
			return errors.New("invalid receiver settings")
		}
	default:
		return errors.New("unknown role")
	}
	if f := s.Files; f != nil {
		if f.MaxDelete < 0 || f.Percent < 0 || f.Percent > 100 {
			return errors.New("invalid deletion limits")
		}
		if f.MaxDelete == 0 {
			f.MaxDelete = 1000
		}
		if f.Percent == 0 {
			f.Percent = 50
		}
		if _, err := f.Exclusions.compile(); err != nil {
			return err
		}
		if s.Role == "receiver" && (len(f.ExcludeFiles) > 0 || len(f.ExcludeDirs) > 0) {
			return errors.New("set exclusions on sender only")
		}
		if s.Sync == nil || !strings.HasPrefix(f.Root, "/") || filepath.ToSlash(filepath.Clean(f.Root)) != f.Root || f.Root == "/" || f.Debounce < 10 || f.Debounce > 60000 || f.Rescan < 10 || f.Rescan > 86400 || (s.Role == "receiver" && (s.MaxConnections < 2 || f.SourcePort != 0)) || (f.SourcePort != 0 && f.SourcePort == s.SourcePort) {
			return errors.New("invalid Linux files settings")
		}
	}
	if s.remoteBackups() {
		port := s.Backup.SourcePort
		if s.Role == "sender" && port != 0 && (port == s.SourcePort || s.Files != nil && port == s.Files.SourcePort) {
			return errors.New("backup.source_port must differ from database and file source ports")
		}
		if s.Role == "receiver" {
			needed := 2 // database and backup
			if s.Files != nil || s.Reverse != nil {
				needed++
			}
			if s.MaxConnections < needed {
				return errors.New("increase max_connections to allow simultaneous backup and replication sessions")
			}
		}
	}
	if s.Generation > 0 && s.Sync == nil {
		return errors.New("generation requires sync")
	}
	if s.Sync != nil {
		if s.Role == "receiver" && s.Reverse != nil && s.MaxConnections < 2 {
			return errors.New("max_connections must allow a replication session and verification")
		}
		if err := s.Sync.validate(s.Role); err != nil {
			return err
		}
	}
	return nil
}
func (s settings) address() string {
	host, port := s.TargetHost, s.TargetPort
	if s.Role == "receiver" {
		host, port = s.ListenHost, s.ListenPort
	}
	return net.JoinHostPort(host, strconv.Itoa(int(port)))
}
func (s settings) timeout() time.Duration { return time.Duration(s.TimeoutSeconds) * time.Second }
