package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func checkPair(t *testing.T, client, server *tls.Config, wantOK bool) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		c, e := l.Accept()
		if e == nil {
			e = exchange(tls.Server(c, server), true, 3*time.Second)
		}
		done <- e
	}()
	raw, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ce := exchange(tls.Client(raw, client), false, 3*time.Second)
	se := <-done
	if (ce == nil) != wantOK || (se == nil) != wantOK {
		t.Fatalf("expected success %v, client %v, server %v", wantOK, ce, se)
	}
}

func TestAutomaticRotation(t *testing.T) {
	base := t.TempDir()
	sender, receiver := filepath.Join(base, "sender"), filepath.Join(base, "receiver")
	if err := initNode("sender", sender); err != nil {
		t.Fatal(err)
	}
	if err := initNode("receiver", receiver); err != nil {
		t.Fatal(err)
	}
	policy := defaultPolicy()
	load := func(local, peer string, server bool) (*tls.Config, *certificateRotation) {
		cfg, r, err := nodeTLS(local, filepath.Join(peer, "node.crt"), server, policy)
		if err != nil {
			t.Fatal(err)
		}
		cfg.NextProtos = []string{"locsync/db/1", fileProtocol}
		return cfg, r
	}
	client, cr := load(sender, receiver, false)
	server, sr := load(receiver, sender, true)
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	client.Time = clock
	server.Time = clock
	checkPair(t, client, server, true)
	first, second := cr.active, sr.active
	v := &syncConfig{Socket: "/run/mariadb/mariadb.sock", Include: selection{}}
	legacy, err := tls.LoadX509KeyPair(filepath.Join(sender, "node.crt"), filepath.Join(sender, "node.key"))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]any{legacy.Certificate[0], v.Socket, v.Include})
	oldID := fmt.Sprintf("%x", sha256.Sum256(raw))
	now = now.AddDate(0, 0, 59)
	checkPair(t, client, server, true)
	if cr.active != first || sr.active != second {
		t.Fatal("premature rotation")
	}
	now = now.AddDate(0, 0, 2)
	files := client.Clone()
	files.NextProtos = []string{fileProtocol}
	checkPair(t, files, server, true)
	if bytes.Equal(first.Leaf.RawSubjectPublicKeyInfo, cr.active.Leaf.RawSubjectPublicKeyInfo) || bytes.Equal(second.Leaf.RawSubjectPublicKeyInfo, sr.active.Leaf.RawSubjectPublicKeyInfo) {
		t.Fatal("leaf keys did not rotate")
	}
	checkPair(t, client, server, true)
	if oldID != streamKey(cr.identity.Raw, v) {
		t.Fatal("stream key changed")
	}
	// A previously paired client still cannot use an expired TLS leaf.
	now = first.Leaf.NotAfter.Add(time.Hour)
	stale := client.Clone()
	stale.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return first, nil }
	checkPair(t, stale, server, false)
	missing := client.Clone()
	missing.GetClientCertificate = nil
	checkPair(t, missing, server, false)
	// Simulate a long outage and restart beyond both original pairing dates.
	now = now.AddDate(2, 0, 0)
	client, cr = load(sender, receiver, false)
	server, _ = load(receiver, sender, true)
	client.Time = clock
	server.Time = clock
	checkPair(t, client, server, true)
	if oldID != streamKey(cr.identity.Raw, v) {
		t.Fatal("stream key changed on restart")
	}
}
func TestCertificatePolicy(t *testing.T) {
	for _, p := range []certificatePolicy{{90, 0}, {30, 30}, {30, 31}, {366, 7}} {
		if p.validate() == nil {
			t.Fatalf("accepted invalid policy %+v", p)
		}
	}
}
