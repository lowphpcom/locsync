package main

import (
	"crypto/tls"
	"golang.org/x/sys/unix"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestFileChanges(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	work := t.TempDir()
	src, dst := t.TempDir(), t.TempDir()
	sender, receiver := filepath.Join(work, "sender"), filepath.Join(work, "receiver")
	must(initNode("sender", sender))
	must(initNode("receiver", receiver))
	clientTLS, err := config(sender, filepath.Join(receiver, "node.crt"), false)
	must(err)
	serverTLS, err := config(receiver, filepath.Join(sender, "node.crt"), true)
	must(err)
	clientTLS.NextProtos = []string{fileProtocol}
	serverTLS.NextProtos = []string{fileProtocol}
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	must(err)
	defer ln.Close()
	s := settings{TargetHost: "127.0.0.1", TargetPort: uint16(ln.Addr().(*net.TCPAddr).Port), TimeoutSeconds: 5, Files: &fileConfig{Root: src}}
	r := settings{NodeDir: receiver, TimeoutSeconds: 5, Files: &fileConfig{Root: dst, Rescan: 60}}
	st := new(fileReceiver)
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	must(err)
	defer unix.Close(fd)
	root, err := os.OpenRoot(src)
	must(err)
	defer root.Close()
	scan := func() manifest {
		m, err := s.scan(fd, root, hashes{}, map[int]bool{})
		must(err)
		return m
	}
	send := func(m manifest, wantFailure bool) {
		ch := make(chan error, 1)
		go func() {
			c, e := ln.Accept()
			if e != nil {
				ch <- e
				return
			}
			defer c.Close()
			ch <- r.receiveFiles(tls.Server(c, serverTLS), st)
		}()
		left := s.sendFiles(clientTLS, root, m)
		right := <-ch
		if (left != nil) != wantFailure || (right != nil) != wantFailure {
			t.Fatalf("send: %v receive: %v", left, right)
		}
	}
	verify := func(name, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dst, name))
		if want == "<missing>" && os.IsNotExist(err) {
			return
		}
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q, %v, want %q", name, got, err, want)
		}
	}
	write := func(name, content string) { must(os.WriteFile(filepath.Join(src, name), []byte(content), 0600)) }
	write("New File", "")
	stale := scan()
	must(os.Rename(src+"/New File", src+"/1"))
	send(stale, true)
	verify("New File", "<missing>")
	send(scan(), false)
	verify("1", "")
	write("other", "")
	must(os.Rename(src+"/1", src+"/2"))
	write("2", "changed")
	send(scan(), false)
	verify("1", "<missing>")
	verify("2", "changed")
	verify("other", "")
	must(os.Remove(src + "/other"))
	must(os.Mkdir(src+"/logs", 0700))
	write("logs/test.txt", "old")
	write("keep.tmp", "old")
	write("remove", "old")
	write("conflict", "old")
	send(scan(), false)
	verify("other", "")
	s.Files.Delete = true
	r.Files.Delete = true
	s.Files.ExcludeDirs = []string{"logs"}
	s.Files.ExcludeFiles = []string{"*.tmp", "private.json"}
	write("logs/test.txt", "new")
	write("keep.tmp", "new")
	write("private.json", "secret")
	must(os.Remove(src + "/remove"))
	must(os.Remove(src + "/conflict"))
	must(os.WriteFile(dst+"/conflict", []byte("new"), 0600))
	must(os.WriteFile(dst+"/receiver-only", []byte("ok"), 0600))
	send(scan(), false)
	verify("logs/test.txt", "old")
	verify("keep.tmp", "old")
	verify("private.json", "<missing>")
	verify("remove", "<missing>")
	verify("conflict", "new")
	verify("receiver-only", "ok")
}
