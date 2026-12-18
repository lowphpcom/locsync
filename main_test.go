package main

import (
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func config(dir, peer string, server bool) (*tls.Config, error) {
	cfg, _, err := nodeTLS(dir, peer, server, defaultPolicy())
	return cfg, err
}

func TestSettings(t *testing.T) {
	for _, name := range []string{"sender/config.json", "receiver/config.json"} {
		s, err := readSettings(name)
		if err != nil || s.address() != "127.0.0.1:19443" {
			t.Fatal(s, err)
		}
	}
	path := filepath.Join(t.TempDir(), "custom.json")
	if err := os.WriteFile(path, []byte(`{"role":"sender","target_host":"::1","target_port":21555,"source_port":33333,"node_dir":"me","peer_cert":"peer.crt","timeout_seconds":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := readSettings(path)
	if err != nil || s.address() != "[::1]:21555" || s.SourcePort != 33333 {
		t.Fatal(s, err)
	}
}
func TestProbe(t *testing.T) {
	root := t.TempDir()
	sender, receiver, other := filepath.Join(root, "sender"), filepath.Join(root, "receiver"), filepath.Join(root, "other")
	for dir, role := range map[string]string{sender: "sender", receiver: "receiver", other: "sender"} {
		if err := initNode(role, dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, dir, proto string
		ok               bool
	}{
		{"trusted", sender, protocol, true}, {"unknown", other, protocol, false}, {"wrong-version", sender, "locsync/9", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, err := config(receiver, filepath.Join(sender, "node.crt"), true)
			if err != nil {
				t.Fatal(err)
			}
			client, err := config(tc.dir, filepath.Join(receiver, "node.crt"), false)
			if err != nil {
				t.Fatal(err)
			}
			client.NextProtos = []string{tc.proto}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			result := make(chan error, 1)
			go func() {
				c, e := ln.Accept()
				if e != nil {
					result <- e
					return
				}
				result <- exchange(tls.Server(c, server), true, 3*time.Second)
			}()
			c, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			ce := exchange(tls.Client(c, client), false, 3*time.Second)
			se := <-result
			if (ce == nil) != tc.ok || (se == nil) != tc.ok {
				t.Fatal(ce, se)
			}
		})
	}
}
