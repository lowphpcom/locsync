package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"
)

const protocol = "locsync/1"
const version = "v0.3.0"

func initNode(role, dir string) error {
	usage := x509.ExtKeyUsageClientAuth
	if role == "receiver" {
		usage = x509.ExtKeyUsageServerAuth
	} else if role != "sender" {
		return errors.New("expected sender or receiver")
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	cert := &x509.Certificate{
		Subject: pkix.Name{CommonName: role}, DNSNames: []string{role + ".locsync"},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		return err
	}
	secret, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, "node.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret}), 0600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "node.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644)
}

// Probe frames are one opcode followed by a 32-byte challenge.
func exchange(c *tls.Conn, server bool, timeout time.Duration) error {
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	if err := c.Handshake(); err != nil {
		return err
	}
	var frame [33]byte
	if server {
		if _, err := io.ReadFull(c, frame[:]); err != nil {
			return err
		}
		if frame[0] != 1 {
			return errors.New("expected PING")
		}
		frame[0] = 2
		_, err := c.Write(frame[:])
		return err
	}
	frame[0] = 1
	rand.Read(frame[1:])
	if _, err := c.Write(frame[:]); err != nil {
		return err
	}
	var reply [33]byte
	if _, err := io.ReadFull(c, reply[:]); err != nil {
		return err
	}
	frame[0] = 2
	if reply != frame {
		return errors.New("invalid PONG")
	}
	return nil
}

func run(args []string) error {
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		fmt.Println("LocSync", version)
		return nil
	}
	if len(args) == 2 && (args[0] == "status" || args[0] == "verify" || args[0] == "seal") {
		s, err := readSettings(args[1])
		if err == nil {
			if args[0] == "seal" {
				if s.Reverse != nil {
					return errors.New("use follow with reverse")
				}
				return s.sendProof("seal")
			}
			return s.inspect(args[0])
		}
		if args[0] != "status" {
			return err
		}
		if _, old := readSource(args[1]); old != nil {
			return err
		}
	}
	if len(args) == 2 && (args[0] == "capture" || args[0] == "catchup" || args[0] == "status") {
		return capture(args[0], args[1])
	}
	if len(args) == 2 && (args[0] == "takeover" || args[0] == "follow" || args[0] == "emergency-takeover" || args[0] == "rejoin" || args[0] == "cancel-follow") {
		return switchService(args[0], args[1])
	}
	if len(args) != 2 || (args[0] != "init" && args[0] != "run" && args[0] != "promote") {
		return fmt.Errorf("usage: locsync version | locsync init|run|promote|takeover|follow|emergency-takeover|rejoin|cancel-follow|verify|seal|capture|catchup|status CONFIG.json")
	}
	s, err := readSettings(args[1])
	if err != nil {
		return err
	}
	if args[0] == "init" {
		if s.Generation != 0 {
			return errors.New("init requires generation zero; keep the original pairing when switching")
		}
		return initNode(s.Role, s.NodeDir)
	}
	server := s.Role == "receiver"
	cfg, rotation, err := directionTLS(s.NodeDir, s.PeerCert, server, s.TLS, s.Generation%2 == 1)
	if err != nil {
		return err
	}
	if args[0] == "promote" && (s.Generation == 0 || server || s.Sync == nil) {
		return errors.New("promote requires the new sender configuration with a positive generation")
	}
	if s.Sync != nil {
		s.localIdentity = rotation.identity.Raw
		lock, err := s.openDirection(args[0] == "promote")
		if err != nil {
			return err
		}
		defer lock.Close()
		if s.Reverse != nil && s.Generation%2 == 1 {
			cfg, rotation, err = directionTLS(s.NodeDir, s.PeerCert, s.Role == "receiver", s.TLS, true)
			if err != nil {
				return err
			}
		}
		log.Printf("active role=%s generation=%d", s.Role, s.Generation)
		if args[0] == "promote" {
			return nil
		}
	}
	stop := make(chan struct{})
	defer close(stop)
	go rotation.maintain(stop)
	if s.Sync != nil {
		s.state = newMonitor(s)
		defer s.state.close()
		if s.Role == "sender" {
			s.out, err = s.openSpool()
			if err != nil {
				return err
			}
			defer s.out.db.Close()
			go s.captureLoop()
		}
		if s.Role == "sender" && s.Backup != nil && s.Backup.Enabled {
			if s.remoteBackups() {
				s.backupWake = make(chan struct{}, 1)
				s.backupPeer = rotation.peerID
			}
			go s.scheduleBackups(stop)
		}
		s.state.update(func(h *health) { h.Initialized = true })
		s.state.flush()
		return s.replicate(cfg, rotation.identity.Raw)
	}
	if !server {
		c, err := (&net.Dialer{Timeout: s.timeout(), LocalAddr: &net.TCPAddr{Port: int(s.SourcePort)}}).Dial("tcp", s.address())
		if err != nil {
			return err
		}
		if err = exchange(tls.Client(c, cfg), false, s.timeout()); err != nil {
			return err
		}
		log.Println("authenticated PONG")
		return nil
	}
	ln, err := net.Listen("tcp", s.address())
	if err != nil {
		return err
	}
	defer ln.Close()
	log.Println("listening", ln.Addr())
	slots := make(chan struct{}, s.MaxConnections)
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			if err := exchange(tls.Server(conn, cfg), true, s.timeout()); err != nil {
				log.Println("probe failed", err)
			}
		}()
	}
}
func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}
