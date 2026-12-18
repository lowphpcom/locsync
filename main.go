package main

import (
	"bytes"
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
	"slices"
	"time"
)

const protocol = "locsync/1"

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

func config(dir, peer string, server bool) (*tls.Config, error) {
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "node.crt"), filepath.Join(dir, "node.key"))
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(peer)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("expected one peer certificate")
	}
	trusted, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(trusted)
	var cfg *tls.Config
	cfg = &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{protocol}, Certificates: []tls.Certificate{pair},
		VerifyConnection: func(s tls.ConnectionState) error {
			if !slices.Contains(cfg.NextProtos, s.NegotiatedProtocol) || len(s.PeerCertificates) == 0 || !trusted.Equal(s.PeerCertificates[0]) {
				return errors.New("unexpected peer or protocol")
			}
			return nil
		}}
	if server {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = pool
	} else {
		cfg.RootCAs = pool
		cfg.ServerName = "receiver.locsync"
	}
	return cfg, nil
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
	if len(args) == 2 && (args[0] == "capture" || args[0] == "catchup" || args[0] == "status") {
		return capture(args[0], args[1])
	}
	if len(args) != 2 || (args[0] != "init" && args[0] != "run") {
		return fmt.Errorf("usage: locsync init|run|capture|catchup|status CONFIG.json")
	}
	s, err := readSettings(args[1])
	if err != nil {
		return err
	}
	if args[0] == "init" {
		return initNode(s.Role, s.NodeDir)
	}
	server := s.Role == "receiver"
	cfg, err := config(s.NodeDir, s.PeerCert, server)
	if err != nil {
		return err
	}
	if s.Sync != nil {
		return s.replicate(cfg)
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
