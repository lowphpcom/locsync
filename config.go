package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type fileConfig struct {
	Exclusions
	SourcePort uint16 `json:"source_port,omitempty"`
	Root       string `json:"root"`
	Debounce   int    `json:"debounce_ms"`
	Rescan     int    `json:"rescan_seconds"`
	Delete     bool   `json:"delete_managed"`
}

const fileProtocol = "locsync/files/2"

type settings struct {
	Generation    uint64 `json:"generation"`
	handoff       *handoff
	localIdentity []byte
	fileTLS       *tls.Config
	fileOnce      *sync.Once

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
	s := settings{fileOnce: new(sync.Once), TLS: defaultPolicy()}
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
	switch s.Role {
	case "sender":
		if s.TargetHost == "" || s.TargetPort == 0 || s.ListenHost != "" || s.ListenPort != 0 || s.MaxConnections != 0 {
			return s, errors.New("invalid sender settings")
		}
	case "receiver":
		if s.ListenHost == "" || s.ListenPort == 0 || s.MaxConnections < 1 || s.MaxConnections > 65535 || s.TargetHost != "" || s.TargetPort != 0 || s.SourcePort != 0 {
			return s, errors.New("invalid receiver settings")
		}
	default:
		return s, errors.New("unknown role")
	}
	if f := s.Files; f != nil {
		if _, err := f.Exclusions.compile(); err != nil {
			return s, err
		}
		if s.Role == "receiver" && (len(f.ExcludeFiles) > 0 || len(f.ExcludeDirs) > 0) {
			return s, errors.New("set exclusions on sender only")
		}
		if s.Sync == nil || !strings.HasPrefix(f.Root, "/") || filepath.ToSlash(filepath.Clean(f.Root)) != f.Root || f.Root == "/" || f.Debounce < 10 || f.Debounce > 60000 || f.Rescan < 10 || f.Rescan > 86400 || (s.Role == "receiver" && (s.MaxConnections < 2 || f.SourcePort != 0)) || (f.SourcePort != 0 && f.SourcePort == s.SourcePort) {
			return s, errors.New("invalid Linux files settings")
		}
	}
	if s.Generation > 0 && s.Sync == nil {
		return s, errors.New("generation requires sync")
	}
	if s.Sync != nil {
		if err := s.Sync.validate(s.Role); err != nil {
			return s, err
		}
	}
	return s, nil
}
func (s settings) address() string {
	host, port := s.TargetHost, s.TargetPort
	if s.Role == "receiver" {
		host, port = s.ListenHost, s.ListenPort
	}
	return net.JoinHostPort(host, strconv.Itoa(int(port)))
}
func (s settings) timeout() time.Duration { return time.Duration(s.TimeoutSeconds) * time.Second }
