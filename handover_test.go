package main

import (
	"path/filepath"
	"testing"
)

func TestHandoffBoundary(t *testing.T) {
	v := &syncConfig{Socket: "/run/local.sock", Include: selection{}}
	a, b := []byte("original A"), []byte("original B")
	oldKey := streamKey(a, v)
	if oldKey != generationKey(a, v, 0) || oldKey == generationKey(a, v, 2) {
		t.Fatal("stream identity must change only on handover")
	}
	s := settings{Generation: 1, Sync: v, localIdentity: a}
	next := generationKey(b, v, 1)
	h := handoff{1, oldKey, "0-11-8,1-15-72", next, "0-22-99"}
	m := message{Key: next, Include: selection{}, Handoff: &h}
	if err := s.checkHandoff(m, "1-15-72,0-11-8"); err != nil {
		t.Fatal(err)
	}
	for _, pos := range []string{"", "0-11-8", "0-11-9,1-15-72", "0-11-7,1-15-72", "0-22-8,1-15-72"} {
		if s.checkHandoff(m, pos) == nil {
			t.Fatalf("accepted divergent head %q", pos)
		}
	}
	m.Include = selection{"shop": {}}
	if s.checkHandoff(m, h.PreviousEnd) == nil {
		t.Fatal("accepted changed filter")
	}
	m.Include = selection{}
	h.Generation = 2
	if s.checkHandoff(m, h.PreviousEnd) == nil {
		t.Fatal("accepted wrong generation")
	}
}
func TestHandoffPairing(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	if err := initNode("sender", a); err != nil {
		t.Fatal(err)
	}
	if err := initNode("receiver", b); err != nil {
		t.Fatal(err)
	}
	receiver, _, err := directionTLS(a, filepath.Join(b, "node.crt"), true, defaultPolicy(), true)
	if err != nil {
		t.Fatal(err)
	}
	sender, _, err := directionTLS(b, filepath.Join(a, "node.crt"), false, defaultPolicy(), true)
	if err != nil {
		t.Fatal(err)
	}
	s := settings{Generation: 1}
	receiver.NextProtos = []string{s.channel("locsync/db/1")}
	sender.NextProtos = receiver.NextProtos
	checkPair(t, sender, receiver, true)
	s.Generation = 3
	sender.NextProtos = []string{s.channel("locsync/db/1")}
	checkPair(t, sender, receiver, false)
}
func TestRejectStaleDirection(t *testing.T) {
	s := settings{NodeDir: t.TempDir(), Role: "sender"}
	db, err := s.openDirection(false)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	s.Role = "receiver"
	s.Generation = 1
	db, err = s.openDirection(false)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	s.Role = "sender"
	for _, g := range []uint64{0, 1, 2, 3} {
		s.Generation = g
		if db, err = s.openDirection(false); err == nil {
			db.Close()
			t.Fatalf("unexpected sender start at %d", g)
		}
	}
}
