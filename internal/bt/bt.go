// Package bt implements the BitTorrent handshake: writing it, reading it and
// checking it, plus an outgoing connection that performs it.
package bt

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/anacrolix/torrent/mse"
)

// Protocol is the handshake's protocol string.
const Protocol = "BitTorrent protocol"

// HandshakeLen is 1 + 19 + 8 + 20 + 20.
const HandshakeLen = 68

// WebTorrentReserved are the reserved bytes WebTorrent 3.x sends from the
// browser (bittorrent-protocol, Peer.handshake with dht=false, fast=true):
// reserved[5] |= 0x10 (BEP 10 extension protocol), reserved[7] |= 0x04
// (BEP 6 fast extension). DHT is off in the browser, so 0x01 is not set.
var WebTorrentReserved = [8]byte{0, 0, 0, 0, 0, 0x10, 0, 0x04}

// Handshake is a parsed handshake.
type Handshake struct {
	Reserved [8]byte
	InfoHash [20]byte
	PeerID   [20]byte
}

// Marshal returns the 68-byte wire form.
func (h Handshake) Marshal() []byte {
	b := make([]byte, 0, HandshakeLen)
	b = append(b, byte(len(Protocol)))
	b = append(b, Protocol...)
	b = append(b, h.Reserved[:]...)
	b = append(b, h.InfoHash[:]...)
	b = append(b, h.PeerID[:]...)
	return b
}

// ErrNotBitTorrent means the first bytes are not a BitTorrent handshake.
var ErrNotBitTorrent = errors.New("not a BitTorrent handshake")

// Parse parses exactly 68 bytes.
func Parse(b []byte) (Handshake, error) {
	var h Handshake
	if len(b) != HandshakeLen {
		return h, fmt.Errorf("handshake is %d bytes, want %d", len(b), HandshakeLen)
	}
	if b[0] != byte(len(Protocol)) || !bytes.Equal(b[1:20], []byte(Protocol)) {
		return h, ErrNotBitTorrent
	}
	copy(h.Reserved[:], b[20:28])
	copy(h.InfoHash[:], b[28:48])
	copy(h.PeerID[:], b[48:68])
	return h, nil
}

// Read reads and parses one handshake. A short read is io.ErrUnexpectedEOF.
func Read(r io.Reader) (Handshake, error) {
	b := make([]byte, HandshakeLen)
	if _, err := io.ReadFull(r, b); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return Handshake{}, fmt.Errorf("reading handshake: %w", err)
	}
	return Parse(b)
}

// ErrInfoHashMismatch means the remote answered for another torrent.
var ErrInfoHashMismatch = errors.New("remote handshake has a different infohash")

// Conn is an outgoing connection whose handshake is done. Reads come from a
// buffer that may already hold the bytes the remote sent after its handshake
// (extended handshake, bitfield…), so always read through Conn.
type Conn struct {
	TCP       net.Conn
	rw        io.ReadWriter
	br        *bufio.Reader
	Remote    Handshake
	Encrypted bool
}

func (c *Conn) Read(p []byte) (int, error)  { return c.br.Read(p) }
func (c *Conn) Write(p []byte) (int, error) { return c.rw.Write(p) }
func (c *Conn) Close() error                { return c.TCP.Close() }

// Encryption selects the outgoing handshake mode.
type Encryption int

const (
	// Prefer tries plaintext, then MSE/PE if the remote drops the connection.
	Prefer Encryption = iota
	// Require uses MSE/PE only.
	Require
	// Disable uses plaintext only.
	Disable
)

// Dialer opens outgoing connections. Dial may be replaced in tests.
type Dialer struct {
	Timeout    time.Duration
	Encryption Encryption
	Dial       func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Connect opens TCP to addr, sends the handshake with the given reserved
// bytes, infohash and peer_id, reads the remote's handshake and checks the
// infohash. The whole exchange is bounded by d.Timeout.
func (d *Dialer) Connect(ctx context.Context, addr netip.AddrPort, local Handshake) (*Conn, error) {
	switch d.Encryption {
	case Require:
		return d.connect(ctx, addr, local, true)
	case Disable:
		return d.connect(ctx, addr, local, false)
	}
	c, err := d.connect(ctx, addr, local, false)
	if err == nil || !retryEncrypted(err) || ctx.Err() != nil {
		return c, err
	}
	c, err2 := d.connect(ctx, addr, local, true)
	if err2 != nil {
		return nil, fmt.Errorf("plaintext: %v; encrypted: %w", err, err2)
	}
	return c, nil
}

// errDropped wraps errors that suggest a peer refused a plaintext handshake.
type errDropped struct{ error }

func (e errDropped) Unwrap() error { return e.error }

func retryEncrypted(err error) bool {
	var d errDropped
	return errors.As(err, &d)
}

func (d *Dialer) connect(ctx context.Context, addr netip.AddrPort, local Handshake, encrypted bool) (*Conn, error) {
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dial := d.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	tcp, err := dial(ctx, "tcp", addr.String())
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			tcp.Close()
		}
	}()
	// Unblock reads and writes when the context ends.
	stop := context.AfterFunc(ctx, func() { tcp.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	var rw io.ReadWriter = tcp
	if encrypted {
		rw, _, err = mse.InitiateHandshakeContext(ctx, tcp, local.InfoHash[:], local.Marshal(), mse.AllSupportedCrypto)
		if err != nil {
			return nil, fmt.Errorf("MSE/PE handshake: %w", err)
		}
	} else if _, err := tcp.Write(local.Marshal()); err != nil {
		return nil, errDropped{fmt.Errorf("sending handshake: %w", err)}
	}
	br := bufio.NewReaderSize(rw, 32<<10)
	remote, err := Read(br)
	if err != nil {
		// A peer that requires encryption either drops a plaintext handshake
		// or answers with its MSE key (not a handshake): both deserve a retry.
		if !encrypted && ctx.Err() == nil {
			err = errDropped{err}
		}
		return nil, err
	}
	if remote.InfoHash != local.InfoHash {
		return nil, fmt.Errorf("%w: got %x, want %x", ErrInfoHashMismatch, remote.InfoHash, local.InfoHash)
	}
	if !stop() {
		return nil, fmt.Errorf("handshake timed out: %w", ctx.Err())
	}
	tcp.SetDeadline(time.Time{})
	ok = true
	return &Conn{TCP: tcp, rw: rw, br: br, Remote: remote, Encrypted: encrypted}, nil
}
