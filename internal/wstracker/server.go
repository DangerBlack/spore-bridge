package wstracker

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Handler receives parsed messages. Calls for one Conn are sequential.
type Handler interface {
	// Announce handles an announce and returns the reply's numbers.
	Announce(c *Conn, a *Announce) (interval, complete, incomplete int)
	// Scrape returns counts for one infohash.
	Scrape(infoHash [20]byte) ScrapeCounts
	// Infohashes lists the infohashes the bridge knows, for "scrape all".
	Infohashes() [][20]byte
	// Disconnected is called once when the socket closes.
	Disconnected(c *Conn)
}

// Conn is one browser WebSocket.
type Conn struct {
	ID     uint64
	Origin string
	Remote string
	ws     *websocket.Conn
	mu     sync.Mutex
	ctx    context.Context
}

// Send writes one text message. Safe for concurrent use.
func (c *Conn) Send(msg []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, msg)
}

// Context ends when the socket closes.
func (c *Conn) Context() context.Context { return c.ctx }

// Server is an http.Handler that upgrades to WebSocket.
type Server struct {
	H      Handler
	Log    *slog.Logger
	nextID atomic.Uint64
	wg     sync.WaitGroup

	closeOnce sync.Once
	closed    chan struct{}
}

func (s *Server) closedCh() chan struct{} {
	s.closeOnce.Do(func() { s.closed = make(chan struct{}) })
	return s.closed
}

// Close ends every open WebSocket. http.Server.Shutdown and Close do not:
// the connections are hijacked.
func (s *Server) Close() {
	ch := s.closedCh()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// MaxMessage bounds one incoming message (an announce with offers is a few
// KiB; coder/websocket's default of 32 KiB is too tight for 10 offers).
const MaxMessage = 1 << 20

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") == "" {
		landing(w, r)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// The gate is served from another origin (https://…): any page may
		// use the bridge while it runs. It only listens on loopback.
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		s.Log.Warn("WebSocket upgrade failed", "remote", r.RemoteAddr, "err", err)
		return
	}
	ws.SetReadLimit(MaxMessage)
	s.wg.Add(1)
	defer s.wg.Done()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	closed := s.closedCh()
	go func() {
		select {
		case <-closed:
			cancel()
		case <-ctx.Done():
		}
	}()
	c := &Conn{ID: s.nextID.Add(1), Origin: r.Header.Get("Origin"), Remote: r.RemoteAddr, ws: ws, ctx: ctx}
	log := s.Log.With("conn", c.ID)
	log.Info("browser connected", "origin", c.Origin)
	defer func() {
		cancel()
		s.H.Disconnected(c)
		ws.CloseNow()
		log.Info("browser disconnected")
	}()
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			if !errors.Is(err, context.Canceled) && websocket.CloseStatus(err) == -1 {
				log.Debug("read", "err", err)
			}
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		log.Debug("message", "data", string(data))
		msg, err := Parse(data)
		if err != nil {
			log.Warn("bad message from browser", "err", err)
			c.Send(Failure("announce", err.Error()))
			continue
		}
		switch m := msg.(type) {
		case *Announce:
			if m.HasAnswer {
				continue // answer to someone else's offer: the bridge sends none
			}
			interval, complete, incomplete := s.H.Announce(c, m)
			if err := c.Send(AnnounceReply(m.InfoHash, interval, complete, incomplete)); err != nil {
				return
			}
		case *Scrape:
			ihs := m.InfoHashes
			if len(ihs) == 0 {
				ihs = s.H.Infohashes()
			}
			files := map[[20]byte]ScrapeCounts{}
			for _, ih := range ihs {
				files[ih] = s.H.Scrape(ih)
			}
			if err := c.Send(ScrapeReply(files)); err != nil {
				return
			}
		}
	}
}

// Wait waits for every connection handler to return.
func (s *Server) Wait() { s.wg.Wait() }

// landing is the page a person sees when opening the bridge in a browser,
// typically https://localhost:8000 to accept the certificate.
func landing(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	scheme, note := "ws", "Over plain http:// the bridge works only from http:// gates (e.g. http://localhost:8080)."
	if r.TLS != nil {
		scheme, note = "wss", "The certificate is accepted in this browser: https:// gates can now reach the bridge. You can close this tab."
	}
	param := scheme + "://" + r.Host
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	fmt.Fprintf(w, `<!doctype html><meta charset=utf-8><title>spore-bridge</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:40em;margin:3em auto;padding:0 1em}code{background:#eee;padding:.1em .3em}</style>
<h1>spore-bridge is running</h1>
<p>%s</p>
<p>Append this to a magnet link: <code>&amp;tr=%s</code></p>
`, html.EscapeString(note), html.EscapeString(param))
}
