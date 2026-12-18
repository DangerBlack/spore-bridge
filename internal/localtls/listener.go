package localtls

import (
	"bufio"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"
)

func sha256Sum(b []byte) [32]byte { return sha256.Sum256(b) }

// tlsHandshakeByte is the first byte of every TLS connection (a handshake
// record). An HTTP request starts with a letter.
const tlsHandshakeByte = 0x16

// sniffTimeout bounds how long a client may stay silent before its first byte.
const sniffTimeout = 10 * time.Second

// Listener serves plain and TLS connections on one port: ws:// and http://
// for http:// pages and the status command, wss:// and https:// for https://
// pages. Each accepted connection is classified by its first byte in its own
// goroutine, so a silent client never blocks Accept.
type Listener struct {
	inner  net.Listener
	config *tls.Config
	conns  chan net.Conn
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	err    error
	wg     sync.WaitGroup
}

// NewListener wraps l. config nil means plain only.
func NewListener(l net.Listener, config *tls.Config) *Listener {
	dl := &Listener{inner: l, config: config, conns: make(chan net.Conn), done: make(chan struct{})}
	dl.wg.Add(1)
	go dl.acceptLoop()
	return dl
}

func (l *Listener) acceptLoop() {
	defer l.wg.Done()
	for {
		c, err := l.inner.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			l.mu.Lock()
			l.err = err
			l.mu.Unlock()
			l.Close()
			return
		}
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			sc, ok := l.classify(c)
			if !ok {
				c.Close()
				return
			}
			select {
			case l.conns <- sc:
			case <-l.done:
				sc.Close()
			}
		}()
	}
}

func (l *Listener) classify(c net.Conn) (net.Conn, bool) {
	c.SetReadDeadline(time.Now().Add(sniffTimeout))
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	c.SetReadDeadline(time.Time{})
	if err != nil {
		return nil, false
	}
	pc := &peekedConn{Conn: c, r: br}
	if first[0] == tlsHandshakeByte && l.config != nil {
		return tls.Server(pc, l.config), true
	}
	return pc, true
}

// Accept returns the next classified connection.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.err != nil && !errors.Is(l.err, net.ErrClosed) {
			return nil, l.err
		}
		return nil, net.ErrClosed
	}
}

// Close stops accepting.
func (l *Listener) Close() error {
	var err error
	l.once.Do(func() {
		close(l.done)
		err = l.inner.Close()
	})
	return err
}

// Addr is the listening address.
func (l *Listener) Addr() net.Addr { return l.inner.Addr() }

// peekedConn reads through the buffer that holds the sniffed byte.
type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
