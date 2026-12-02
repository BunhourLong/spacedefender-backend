package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

// startServer runs a real HTTPS + WebTransport server on loopback; rooms are stepped by hand.
func startServer(t *testing.T, cfg config) (*server, string) {
	t.Helper()
	cert, hash, err := selfSigned(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	udp, tcp, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(cfg, hash, "")
	s.rooms.run = func(*room) {}
	go func() { _ = s.serve(udp, tcp, cert) }()
	t.Cleanup(func() { udp.Close(); tcp.Close() })
	return s, fmt.Sprintf("https://127.0.0.1:%d", tcp.Addr().(*net.TCPAddr).Port)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !ok() {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		case <-tick.C:
		}
	}
}

func TestSessionLongerThanSeatGraceKeepsSeatAfterDropping(t *testing.T) {
	s, base := startServer(t, config{seatGrace: 300 * time.Millisecond, emptyTTL: time.Minute, runLength: time.Minute})
	a, _ := s.rooms.create(time.Now())
	r := mustRoom(t, s.rooms, a.Room)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := dial(ctx, base, s.certHash)
	if err != nil {
		t.Fatal(err)
	}
	str, err := sess.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(str, `{"t":"hello","room":%q,"token":%q}`+"\n", a.Room, a.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(str).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	online := func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.players[0] != nil && r.players[0].conn != nil }
	eventually(t, "attach", online)
	// The scenario itself: a session that lasts longer than the grace period, then drops.
	<-time.After(2 * s.rooms.cfg.seatGrace)
	_ = sess.CloseWithError(0, "page reloaded")
	eventually(t, "detach", func() bool { return !online() })
	r.step(time.Now())
	if r.players[0] == nil {
		t.Fatal("a seat that just dropped lost its score: grace was measured from the session start")
	}
}

func TestSilentSessionsAreClosedWhenTheHelloStalls(t *testing.T) {
	old := helloTimeout
	helloTimeout = 200 * time.Millisecond
	t.Cleanup(func() { helloTimeout = old })
	s, base := startServer(t, config{seatGrace: time.Minute, emptyTTL: time.Minute, runLength: time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := dial(ctx, base, s.certHash)
	if err != nil {
		t.Fatal(err)
	}
	str, err := sess.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := str.Write([]byte(`{"t":"hel`)); err != nil { // never finishes the line
		t.Fatal(err)
	}
	select {
	case <-sess.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a session that never finished its hello was kept open")
	}
}
