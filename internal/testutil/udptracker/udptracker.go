// Package udptracker is a minimal BEP 15 UDP tracker for tests. It answers
// every announce with a fixed list of IPv4 peers and records the events.
package udptracker

import (
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
)

// Tracker is a running fake tracker.
type Tracker struct {
	conn   net.PacketConn
	peers  []netip.AddrPort
	mu     sync.Mutex
	events []Event
}

// Event is one announce received.
type Event struct {
	InfoHash [20]byte
	Event    uint32 // 0 none, 1 completed, 2 started, 3 stopped
	Port     uint16
}

// Start listens on 127.0.0.1.
func Start(peers []netip.AddrPort) (*Tracker, error) {
	c, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	t := &Tracker{conn: c, peers: peers}
	go t.serve()
	return t, nil
}

// URL is the announce URL.
func (t *Tracker) URL() string { return "udp://" + t.conn.LocalAddr().String() + "/announce" }

// Close stops the tracker.
func (t *Tracker) Close() { t.conn.Close() }

// Events returns the announces received so far.
func (t *Tracker) Events() []Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Event(nil), t.events...)
}

func (t *Tracker) serve() {
	buf := make([]byte, 2048)
	for {
		n, from, err := t.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		b := buf[:n]
		if n < 16 {
			continue
		}
		action := binary.BigEndian.Uint32(b[8:12])
		tid := b[12:16]
		switch action {
		case 0: // connect
			out := make([]byte, 16)
			copy(out[4:8], tid)
			binary.BigEndian.PutUint64(out[8:], 0x1234)
			t.conn.WriteTo(out, from)
		case 1: // announce
			if n < 98 {
				continue
			}
			var e Event
			copy(e.InfoHash[:], b[16:36])
			e.Event = binary.BigEndian.Uint32(b[80:84])
			e.Port = binary.BigEndian.Uint16(b[96:98])
			t.mu.Lock()
			t.events = append(t.events, e)
			t.mu.Unlock()
			out := make([]byte, 20, 20+6*len(t.peers))
			binary.BigEndian.PutUint32(out[0:], 1)
			copy(out[4:8], tid)
			binary.BigEndian.PutUint32(out[8:], 60)
			binary.BigEndian.PutUint32(out[16:], uint32(len(t.peers)))
			for _, p := range t.peers {
				a := p.Addr().As4()
				out = append(out, a[:]...)
				out = binary.BigEndian.AppendUint16(out, p.Port())
			}
			t.conn.WriteTo(out, from)
		}
	}
}
