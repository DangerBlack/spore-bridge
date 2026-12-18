package bt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/anacrolix/torrent/mse"
)

func ih(b byte) (h [20]byte) {
	for i := range h {
		h[i] = b
	}
	return
}

func TestMarshalParse(t *testing.T) {
	h := Handshake{Reserved: WebTorrentReserved, InfoHash: ih(0xaa), PeerID: ih(0xbb)}
	b := h.Marshal()
	if len(b) != HandshakeLen || b[0] != 19 || string(b[1:20]) != Protocol {
		t.Fatalf("bad wire form %x", b)
	}
	got, err := Parse(b)
	if err != nil || got != h {
		t.Fatalf("got %+v %v", got, err)
	}
	b[3] = 'x'
	if _, err := Parse(b); !errors.Is(err, ErrNotBitTorrent) {
		t.Fatalf("corrupt protocol accepted: %v", err)
	}
}

func TestReadTruncated(t *testing.T) {
	h := Handshake{InfoHash: ih(1), PeerID: ih(2)}.Marshal()
	_, err := Read(bytes.NewReader(h[:40]))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v", err)
	}
}

// fakePeer accepts one connection and answers with infoHash.
func fakePeer(t *testing.T, answer [20]byte, after []byte, encrypted bool) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var rw io.ReadWriter = c
				if encrypted {
					var err error
					rw, _, err = mse.ReceiveHandshake(context.Background(), c, func(f func([]byte) bool) { f(answer[:]) }, mse.DefaultCryptoSelector)
					if err != nil {
						return // plaintext attempt: drop it, like a "require encryption" peer
					}
				}
				if _, err := Read(rw); err != nil {
					return
				}
				out := Handshake{InfoHash: answer, PeerID: ih(0xcc)}.Marshal()
				rw.Write(append(out, after...))
				io.Copy(io.Discard, rw)
			}(c)
		}
	}()
	return netip.MustParseAddrPort(ln.Addr().String())
}

func TestConnectOK(t *testing.T) {
	addr := fakePeer(t, ih(7), []byte("extra"), false)
	d := Dialer{Timeout: 2 * time.Second, Encryption: Disable}
	c, err := d.Connect(context.Background(), addr, Handshake{InfoHash: ih(7), PeerID: ih(9)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Remote.PeerID != ih(0xcc) {
		t.Fatalf("peer id %x", c.Remote.PeerID)
	}
	// Bytes after the handshake must not be lost in the buffer.
	buf := make([]byte, 5)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "extra" {
		t.Fatalf("got %q %v", buf, err)
	}
}

func TestConnectWrongInfoHash(t *testing.T) {
	addr := fakePeer(t, ih(8), nil, false)
	d := Dialer{Timeout: 2 * time.Second, Encryption: Disable}
	_, err := d.Connect(context.Background(), addr, Handshake{InfoHash: ih(7), PeerID: ih(9)})
	if !errors.Is(err, ErrInfoHashMismatch) {
		t.Fatalf("got %v", err)
	}
}

func TestConnectDeadPeer(t *testing.T) {
	// A listener that never answers.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	d := Dialer{Timeout: 300 * time.Millisecond, Encryption: Disable}
	start := time.Now()
	_, err := d.Connect(context.Background(), netip.MustParseAddrPort(ln.Addr().String()), Handshake{InfoHash: ih(7)})
	if err == nil {
		t.Fatal("silent peer accepted")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout not honoured: %v", time.Since(start))
	}
}

func TestConnectEncryptedFallback(t *testing.T) {
	addr := fakePeer(t, ih(5), []byte("after"), true)
	d := Dialer{Timeout: 3 * time.Second, Encryption: Prefer}
	c, err := d.Connect(context.Background(), addr, Handshake{InfoHash: ih(5), PeerID: ih(9)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !c.Encrypted {
		t.Fatal("expected MSE connection")
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "after" {
		t.Fatalf("got %q %v", buf, err)
	}
	d.Encryption = Disable
	if _, err := d.Connect(context.Background(), addr, Handshake{InfoHash: ih(5)}); err == nil {
		t.Fatal("plaintext accepted by encrypted-only peer")
	}
}
