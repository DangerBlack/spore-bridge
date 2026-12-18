package pipe

import (
	"context"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/DangerBlack/spore-bridge/internal/bt"
)

func id(b byte) (h [20]byte) {
	for i := range h {
		h[i] = b
	}
	return
}

type rig struct {
	browser, swarm net.Conn // the far ends
	p              *Pipe
	done           chan error
}

func start(t *testing.T, ih [20]byte) *rig {
	dcNear, browser := net.Pipe()
	tcpNear, swarm := net.Pipe()
	r := &rig{browser: browser, swarm: swarm, p: New(dcNear, tcpNear), done: make(chan error, 1)}
	remoteHS := bt.Handshake{InfoHash: ih, PeerID: id(0xee)}
	go func() { r.done <- r.p.Run(context.Background(), remoteHS, ih, Limits{}) }()
	return r
}

func readN(t *testing.T, c net.Conn, n int) []byte {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("read: %v", err)
	}
	return b
}

func TestHandshakeSwapAndPipe(t *testing.T) {
	before := runtime.NumGoroutine()
	ih := id(1)
	r := start(t, ih)
	hs, err := bt.Parse(readN(t, r.browser, bt.HandshakeLen))
	if err != nil || hs.PeerID != id(0xee) {
		t.Fatalf("browser got %+v %v", hs, err)
	}
	// Browser handshake plus a message in the same write: handshake is
	// swallowed, the message reaches the swarm.
	go r.browser.Write(append(bt.Handshake{InfoHash: ih, PeerID: id(2)}.Marshal(), "hello"...))
	if got := string(readN(t, r.swarm, 5)); got != "hello" {
		t.Fatalf("swarm got %q", got)
	}
	go r.swarm.Write([]byte("piece"))
	if got := string(readN(t, r.browser, 5)); got != "piece" {
		t.Fatalf("browser got %q", got)
	}
	// Teardown: closing the swarm side closes the browser side.
	r.swarm.Close()
	select {
	case <-r.done:
	case <-time.After(2 * time.Second):
		t.Fatal("pipe did not stop when TCP closed")
	}
	r.browser.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := r.browser.Read(make([]byte, 1)); err == nil {
		t.Fatal("data channel side still open")
	}
	if r.p.Up.Load() != 5 || r.p.Down.Load() != 5 {
		t.Fatalf("counters up=%d down=%d", r.p.Up.Load(), r.p.Down.Load())
	}
	r.browser.Close()
	waitGoroutines(t, before)
}

func TestBrowserCloseClosesTCP(t *testing.T) {
	before := runtime.NumGoroutine()
	ih := id(3)
	r := start(t, ih)
	readN(t, r.browser, bt.HandshakeLen)
	go r.browser.Write(bt.Handshake{InfoHash: ih}.Marshal())
	time.Sleep(50 * time.Millisecond)
	r.browser.Close()
	<-r.done
	r.swarm.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := r.swarm.Read(make([]byte, 1)); err == nil {
		t.Fatal("TCP side still open")
	}
	r.swarm.Close()
	waitGoroutines(t, before)
}

func TestWrongBrowserInfoHash(t *testing.T) {
	r := start(t, id(4))
	readN(t, r.browser, bt.HandshakeLen)
	go r.browser.Write(bt.Handshake{InfoHash: id(5)}.Marshal())
	select {
	case err := <-r.done:
		if err == nil {
			t.Fatal("wrong infohash accepted")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pipe kept running")
	}
}

func waitGoroutines(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > want {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines: %d > %d\n%s", runtime.NumGoroutine(), want, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}
