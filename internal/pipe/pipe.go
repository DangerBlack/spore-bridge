// Package pipe joins a detached data channel and a TCP connection whose
// BitTorrent handshake is already done.
package pipe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/DangerBlack/spore-bridge/internal/bt"
	"golang.org/x/time/rate"
)

// MessageBuf is the read buffer for the data channel. A detached data channel
// returns io.ErrShortBuffer if a message does not fit, so it must exceed the
// largest message WebTorrent sends (a 16 KiB block plus header; Chrome caps
// messages at 256 KiB).
const MessageBuf = 256 << 10

// tcpChunk is the largest write to the data channel.
const tcpChunk = 16 << 10

// Limits are shared by every pipe. nil means unlimited.
type Limits struct {
	Up   *rate.Limiter // browser → swarm
	Down *rate.Limiter // swarm → browser
}

// NewLimiter returns a limiter for kBps (nil if kBps is nil).
func NewLimiter(kBps *int) *rate.Limiter {
	if kBps == nil {
		return nil
	}
	bps := *kBps * 1024
	burst := max(bps, MessageBuf)
	return rate.NewLimiter(rate.Limit(bps), burst)
}

// Pipe is a running data channel ⇄ TCP pipe.
type Pipe struct {
	Up, Down atomic.Int64 // bytes browser → swarm, swarm → browser
	dc       io.ReadWriteCloser
	remote   io.ReadWriteCloser
	once     sync.Once
	cancel   context.CancelFunc
}

// New prepares a pipe. Run starts it.
func New(dc, remote io.ReadWriteCloser) *Pipe {
	return &Pipe{dc: dc, remote: remote}
}

// Close tears both sides down. It is idempotent.
func (p *Pipe) Close() {
	p.once.Do(func() {
		if p.cancel != nil {
			p.cancel()
		}
		p.dc.Close()
		p.remote.Close()
	})
}

// Run gives the browser the remote's handshake, swallows the browser's own
// handshake (already sent to the remote on its behalf) after checking its
// infohash, then copies bytes both ways until either side closes or ctx ends.
// It returns after both copy goroutines have exited and both sides are closed.
func (p *Pipe) Run(ctx context.Context, remoteHS bt.Handshake, infoHash [20]byte, lim Limits) error {
	ctx, p.cancel = context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, p.Close)
	defer stop()
	defer p.Close()

	if _, err := p.dc.Write(remoteHS.Marshal()); err != nil {
		return fmt.Errorf("sending remote handshake to browser: %w", err)
	}
	buf := make([]byte, MessageBuf)
	var got []byte
	for len(got) < bt.HandshakeLen {
		n, err := p.dc.Read(buf)
		if err != nil {
			return fmt.Errorf("waiting for browser handshake: %w", err)
		}
		got = append(got, buf[:n]...)
	}
	hs, err := bt.Parse(got[:bt.HandshakeLen])
	if err != nil {
		return fmt.Errorf("browser handshake: %w", err)
	}
	if hs.InfoHash != infoHash {
		return fmt.Errorf("browser handshake is for infohash %x, want %x", hs.InfoHash, infoHash)
	}
	if rest := got[bt.HandshakeLen:]; len(rest) > 0 {
		if err := write(ctx, p.remote, rest, lim.Up, &p.Up); err != nil {
			return err
		}
	}

	errc := make(chan error, 2)
	go func() { // browser → swarm
		errc <- copyLoop(ctx, p.remote, p.dc, buf, lim.Up, &p.Up)
	}()
	go func() { // swarm → browser
		errc <- copyLoop(ctx, p.dc, p.remote, make([]byte, tcpChunk), lim.Down, &p.Down)
	}()
	err = <-errc
	p.Close()
	<-errc
	if errors.Is(err, io.EOF) || ctx.Err() != nil {
		return nil
	}
	return err
}

func copyLoop(ctx context.Context, dst io.Writer, src io.Reader, buf []byte, lim *rate.Limiter, count *atomic.Int64) error {
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if werr := write(ctx, dst, buf[:n], lim, count); werr != nil {
				return werr
			}
		}
		if err != nil {
			return err
		}
	}
}

func write(ctx context.Context, dst io.Writer, b []byte, lim *rate.Limiter, count *atomic.Int64) error {
	for len(b) > 0 {
		chunk := b
		if len(chunk) > tcpChunk {
			chunk = chunk[:tcpChunk]
		}
		if lim != nil {
			if err := lim.WaitN(ctx, len(chunk)); err != nil {
				return err
			}
		}
		n, err := dst.Write(chunk)
		count.Add(int64(n))
		if err != nil {
			return err
		}
		b = b[len(chunk):]
	}
	return nil
}
