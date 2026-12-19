package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type certificatePolicy struct {
	ValidityDays    int `json:"validity_days"`
	RenewBeforeDays int `json:"renew_before_days"`
}

func defaultPolicy() certificatePolicy {
	return certificatePolicy{ValidityDays: 90, RenewBeforeDays: 30}
}
func (p certificatePolicy) validate() error {
	if p.ValidityDays < 2 || p.ValidityDays > 365 || p.RenewBeforeDays < 1 || p.RenewBeforeDays >= p.ValidityDays {
		return errors.New("tls requires 1 <= renew_before_days < validity_days <= 365")
	}
	return nil
}

type certificateRotation struct {
	identity *x509.Certificate
	peerID   [sha256.Size]byte
	signer   ed25519.PrivateKey
	role     string
	policy   certificatePolicy
	mu       sync.Mutex
	active   *tls.Certificate
}

// node.crt is the original, out-of-band public key pin. It is not sent as
// the TLS leaf. In particular its DER must remain stable for legacy GTIDs.
func checkIdentity(cert *x509.Certificate, role string) error {
	if cert.PublicKeyAlgorithm != x509.Ed25519 || cert.Subject.CommonName != role || cert.VerifyHostname(role+".locsync") != nil ||
		!bytes.Equal(cert.RawIssuer, cert.RawSubject) || cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) != nil {
		return fmt.Errorf("invalid %s pairing identity", role)
	}
	return nil
}

// LocSync v1 pairing certificates were self-signed end entities, not CAs.
// Import just the explicitly pinned public key as a role-limited trust anchor.
// Its wrapper is local only, signed by a throwaway key and never transmitted.
// Go's normal TLS path, time, hostname and EKU checks still apply to leaves.
func pinnedRoots(peer *x509.Certificate, usage x509.ExtKeyUsage) (*x509.CertPool, error) {
	_, temporary, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	parent := &x509.Certificate{Subject: pkix.Name{CommonName: "LocSync local trust store"}}
	anchor := &x509.Certificate{
		Subject: peer.Subject, RawSubject: peer.RawSubject,
		NotBefore: time.Unix(0, 0), NotAfter: time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		PublicKey: peer.PublicKey, IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, anchor, parent, peer.PublicKey, temporary)
	if err != nil {
		return nil, err
	}
	trusted, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(trusted)
	return roots, nil
}

func (r *certificateRotation) issue(now time.Time) (*tls.Certificate, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	usage := x509.ExtKeyUsageClientAuth
	if r.role == "receiver" {
		usage = x509.ExtKeyUsageServerAuth
	}
	leaf := &x509.Certificate{
		Subject: pkix.Name{CommonName: r.role}, DNSNames: []string{r.role + ".locsync"},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.AddDate(0, 0, r.policy.ValidityDays),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, r.identity, pub, r.signer)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	if err = r.identity.CheckSignature(parsed.SignatureAlgorithm, parsed.RawTBSCertificate, parsed.Signature); err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, nil
}

// Publish immutable pairs under a lock shared by all TLS channels. A failed
// renewal may reuse the previous pair only while it is actually valid.
func (r *certificateRotation) current(now time.Time) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now = now.UTC()
	valid := r.active != nil && !now.Before(r.active.Leaf.NotBefore) && now.Before(r.active.Leaf.NotAfter)
	if valid && now.Before(r.active.Leaf.NotAfter.AddDate(0, 0, -r.policy.RenewBeforeDays)) {
		return r.active, nil
	}
	next, err := r.issue(now)
	if err != nil {
		if valid {
			log.Printf("TLS renewal failed, keeping current certificate until %s: %v", r.active.Leaf.NotAfter, err)
			return r.active, nil
		}
		return nil, err
	}
	r.active = next
	log.Printf("TLS %s certificate issued, expires %s", r.role, next.Leaf.NotAfter.Format(time.RFC3339))
	return next, nil
}

func (r *certificateRotation) maintain(stop <-chan struct{}) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if _, err := r.current(time.Now()); err != nil {
				log.Printf("TLS renewal failed: %v", err)
			}
		}
	}
}

func nodeTLS(dir, peer string, server bool, policy certificatePolicy) (*tls.Config, *certificateRotation, error) {
	return directionTLS(dir, peer, server, policy, false)
}
func directionTLS(dir, peer string, server bool, policy certificatePolicy, reversed bool) (*tls.Config, *certificateRotation, error) {
	if err := policy.validate(); err != nil {
		return nil, nil, err
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "node.crt"), filepath.Join(dir, "node.key"))
	if err != nil {
		return nil, nil, err
	}
	local, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	role, other := "sender", "receiver"
	usage := x509.ExtKeyUsageServerAuth
	if server {
		role, other = "receiver", "sender"
		usage = x509.ExtKeyUsageClientAuth
	}
	pinnedRole, pinnedPeer := role, other
	if reversed {
		pinnedRole, pinnedPeer = other, role
	}
	if err = checkIdentity(local, pinnedRole); err != nil {
		return nil, nil, err
	}
	key, ok := pair.PrivateKey.(ed25519.PrivateKey)
	if !ok {
		return nil, nil, errors.New("expected Ed25519 node.key")
	}
	data, err := os.ReadFile(peer)
	if err != nil {
		return nil, nil, err
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, nil, errors.New("expected one peer certificate")
	}
	trusted, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	if err = checkIdentity(trusted, pinnedPeer); err != nil {
		return nil, nil, err
	}
	roots, err := pinnedRoots(trusted, usage)
	if err != nil {
		return nil, nil, err
	}
	rot := &certificateRotation{identity: local, peerID: sha256.Sum256(trusted.RawSubjectPublicKeyInfo), signer: key, role: role, policy: policy}
	if _, err = rot.current(time.Now()); err != nil {
		return nil, nil, err
	}
	cfg := &tls.Config{Time: time.Now, MinVersion: tls.VersionTLS13, NextProtos: []string{protocol}, SessionTicketsDisabled: true}
	cfg.VerifyConnection = func(s tls.ConnectionState) error {
		if !slices.Contains(cfg.NextProtos, s.NegotiatedProtocol) || len(s.PeerCertificates) != 1 || len(s.VerifiedChains) == 0 {
			return errors.New("unexpected peer or protocol")
		}
		leaf := s.PeerCertificates[0]
		if leaf.IsCA || leaf.Subject.CommonName != other || leaf.VerifyHostname(other+".locsync") != nil || !slices.Contains(leaf.ExtKeyUsage, usage) || leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
			return errors.New("wrong TLS peer role")
		}
		return trusted.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature)
	}
	if server {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = roots
		cfg.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return rot.current(cfg.Time()) }
	} else {
		cfg.RootCAs = roots
		cfg.ServerName = "receiver.locsync"
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return rot.current(cfg.Time()) }
	}
	return cfg, rot, nil
}
