// Package bridge ties the pieces together: for every (browser, infohash) it
// looks remote peers up, opens TCP and performs the BitTorrent handshake on
// the browser's behalf, and only then answers one of the browser's offers and
// pipes the data channel to the TCP connection.
package bridge

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net/netip"
	"sort"
	"sync"
	"time"

	"github.com/DangerBlack/spore-bridge/internal/bt"
	"github.com/DangerBlack/spore-bridge/internal/peers"
	"github.com/DangerBlack/spore-bridge/internal/pipe"
	"github.com/DangerBlack/spore-bridge/internal/rtc"
	"github.com/DangerBlack/spore-bridge/internal/wstracker"
	"github.com/pion/webrtc/v4"
)

// Finder looks peers up (peers.Finder in production).
type Finder interface {
	Lookup(ctx context.Context, infoHash [20]byte) <-chan peers.Found
}

// Options configure a Bridge.
type Options struct {
	Finder             Finder
	Dialer             *bt.Dialer
	Limits             pipe.Limits
	MaxPipesPerTorrent int
	MaxPipesTotal      int
	Log                *slog.Logger
}

// Tunables. Variables so tests can shorten them.
var (
	// OfferTTL: WebTorrent destroys an unanswered offer after 50 s
	// (OFFER_TIMEOUT in websocket-tracker.js); stay well below it.
	OfferTTL = 40 * time.Second
	// ReadyTTL is how long a handshaken TCP connection waits for an offer.
	ReadyTTL = 45 * time.Second
	// DataChannelTimeout is how long an answered offer may take to open its
	// data channel before the PeerConnection is released.
	DataChannelTimeout = 30 * time.Second
	// FastInterval is the announce interval asked of the browser while the
	// bridge has peers it could connect (fresh offers are needed); otherwise
	// SlowInterval.
	FastInterval = 10
	SlowInterval = 60
	// RelookupAfter is the minimum time between lookups for one session.
	RelookupAfter = 2 * time.Minute
	// RetryFailedAfter is how long a peer that failed is skipped.
	RetryFailedAfter = 5 * time.Minute
	// MaxDialsPerTorrent bounds concurrent TCP handshakes per session.
	MaxDialsPerTorrent = 8
	// IdleSessionTTL closes a session with no pipes and no announces.
	IdleSessionTTL = 5 * time.Minute
)

// Bridge implements wstracker.Handler.
type Bridge struct {
	opts Options
	log  *slog.Logger
	api  *webrtc.API
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu       sync.Mutex
	sessions map[sessionKey]*session
	inUse    map[[20]byte]map[netip.AddrPort]bool // per infohash, across sessions
	busy     int                                  // dials + ready + pipes, all sessions
}

type sessionKey struct {
	conn     uint64
	infoHash [20]byte
}

// New creates a bridge. Close stops it.
func New(opts Options) *Bridge {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Bridge{
		opts:     opts,
		log:      opts.Log,
		api:      rtc.NewAPI(),
		ctx:      ctx,
		stop:     cancel,
		sessions: map[sessionKey]*session{},
		inUse:    map[[20]byte]map[netip.AddrPort]bool{},
	}
}

// Close tears every session down and waits for all goroutines.
func (b *Bridge) Close() {
	b.stop()
	b.wg.Wait()
}

func hexID(id [20]byte) string { return hex.EncodeToString(id[:]) }

// Announce implements wstracker.Handler.
func (b *Bridge) Announce(c *wstracker.Conn, a *wstracker.Announce) (int, int, int) {
	key := sessionKey{c.ID, a.InfoHash}
	b.mu.Lock()
	s := b.sessions[key]
	if a.Event == "stopped" {
		b.mu.Unlock()
		if s != nil {
			s.log.Info("browser stopped the torrent")
			s.cancel()
		}
		return SlowInterval, 0, 0
	}
	if s == nil {
		if b.ctx.Err() != nil {
			b.mu.Unlock()
			return SlowInterval, 0, 0
		}
		s = b.newSession(c, a)
		b.sessions[key] = s
		b.wg.Add(1)
		go s.run()
		s.log.Info("infohash requested", "origin", c.Origin)
	}
	b.mu.Unlock()
	return s.announce(a)
}

// Scrape implements wstracker.Handler.
func (b *Bridge) Scrape(ih [20]byte) wstracker.ScrapeCounts {
	b.mu.Lock()
	defer b.mu.Unlock()
	var c wstracker.ScrapeCounts
	for k, s := range b.sessions {
		if k.infoHash == ih {
			s.mu.Lock()
			c.Complete += len(s.pipes)
			c.Incomplete += len(s.queue) + len(s.pipes)
			s.mu.Unlock()
		}
	}
	return c
}

// Infohashes implements wstracker.Handler.
func (b *Bridge) Infohashes() [][20]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := map[[20]byte]bool{}
	var out [][20]byte
	for k := range b.sessions {
		if !seen[k.infoHash] {
			seen[k.infoHash] = true
			out = append(out, k.infoHash)
		}
	}
	return out
}

// Disconnected implements wstracker.Handler: every session of the socket
// ends, and with it its pipes.
func (b *Bridge) Disconnected(c *wstracker.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, s := range b.sessions {
		if k.conn == c.ID {
			s.cancel()
		}
	}
}

// reserve claims addr for ih and one global slot. It fails if the address is
// already used for this infohash or the global limit is reached.
func (b *Bridge) reserve(ih [20]byte, addr netip.AddrPort) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.busy >= b.opts.MaxPipesTotal {
		return false
	}
	m := b.inUse[ih]
	if m == nil {
		m = map[netip.AddrPort]bool{}
		b.inUse[ih] = m
	}
	if m[addr] {
		return false
	}
	m[addr] = true
	b.busy++
	return true
}

func (b *Bridge) release(ih [20]byte, addr netip.AddrPort) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if m := b.inUse[ih]; m != nil && m[addr] {
		delete(m, addr)
		if len(m) == 0 {
			delete(b.inUse, ih)
		}
		b.busy--
	}
}

func (b *Bridge) globalFull() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.busy >= b.opts.MaxPipesTotal
}

func (b *Bridge) removeSession(s *session) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessions[s.key] == s {
		delete(b.sessions, s.key)
	}
}

// ---------------------------------------------------------------- session

type pendingOffer struct {
	wstracker.Offer
	at time.Time
}

type pipeEntry struct {
	p         *pipe.Pipe
	addr      netip.AddrPort
	source    string
	peerID    [20]byte
	encrypted bool
	since     time.Time
}

type session struct {
	b      *Bridge
	key    sessionKey
	conn   *wstracker.Conn
	ih     [20]byte
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	unlink func() bool // detaches cancel from the socket's context
	wake   chan struct{}

	mu           sync.Mutex
	browserID    [20]byte
	offers       []pendingOffer
	offersChange chan struct{} // closed and replaced when offers arrive
	queue        []peers.Found
	tried        map[netip.AddrPort]time.Time // retry not before
	dialing      int
	ready        int
	pipes        map[*pipe.Pipe]*pipeEntry
	looking      bool
	lastLookup   time.Time
	lastAnnounce time.Time
	found        int
}

func (b *Bridge) newSession(c *wstracker.Conn, a *wstracker.Announce) *session {
	ctx, cancel := context.WithCancel(b.ctx)
	return &session{
		unlink:       context.AfterFunc(c.Context(), cancel),
		b:            b,
		key:          sessionKey{c.ID, a.InfoHash},
		conn:         c,
		ih:           a.InfoHash,
		log:          b.log.With("infohash", hexID(a.InfoHash), "conn", c.ID),
		ctx:          ctx,
		cancel:       cancel,
		wake:         make(chan struct{}, 1),
		browserID:    a.PeerID,
		lastAnnounce: time.Now(), // run() may look before announce() records it
		offersChange: make(chan struct{}),
		tried:        map[netip.AddrPort]time.Time{},
		pipes:        map[*pipe.Pipe]*pipeEntry{},
	}
}

func (s *session) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *session) announce(a *wstracker.Announce) (interval, complete, incomplete int) {
	s.mu.Lock()
	now := time.Now()
	s.lastAnnounce = now
	if a.PeerID != s.browserID {
		// Same socket and torrent, new client instance: handshakes from now
		// on carry the new id.
		s.browserID = a.PeerID
	}
	for _, o := range a.Offers {
		s.offers = append(s.offers, pendingOffer{o, now})
	}
	if len(a.Offers) > 0 {
		close(s.offersChange)
		s.offersChange = make(chan struct{})
	}
	s.expireOffersLocked(now)
	interval = SlowInterval
	if s.wantsMoreLocked() {
		interval = FastInterval
	}
	complete, incomplete = len(s.pipes), s.found
	s.log.Debug("announce", "event", a.Event, "offers", len(a.Offers), "live_offers", len(s.offers), "interval", interval)
	s.mu.Unlock()
	s.signal()
	return
}

func (s *session) expireOffersLocked(now time.Time) {
	i := 0
	for _, o := range s.offers {
		if now.Sub(o.at) < OfferTTL {
			s.offers[i] = o
			i++
		}
	}
	clear(s.offers[i:])
	s.offers = s.offers[:i]
}

// wantsMoreLocked: are there (or will there soon be) connections waiting for
// offers?
func (s *session) wantsMoreLocked() bool {
	if len(s.pipes) >= s.b.opts.MaxPipesPerTorrent {
		return false
	}
	return s.ready > 0 || s.dialing > 0 || len(s.queue) > 0 || s.looking
}

// takeOffer returns the freshest live offer, or waits for one until ReadyTTL.
func (s *session) takeOffer() (wstracker.Offer, bool) {
	deadline := time.NewTimer(ReadyTTL)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		s.expireOffersLocked(time.Now())
		if n := len(s.offers); n > 0 {
			o := s.offers[n-1]
			s.offers = s.offers[:n-1]
			s.mu.Unlock()
			return o.Offer, true
		}
		ch := s.offersChange
		s.mu.Unlock()
		select {
		case <-ch:
		case <-deadline.C:
			return wstracker.Offer{}, false
		case <-s.ctx.Done():
			return wstracker.Offer{}, false
		}
	}
}

func (s *session) run() {
	defer s.b.wg.Done()
	var wg sync.WaitGroup
	defer func() {
		s.cancel()
		s.unlink()
		wg.Wait()
		s.b.removeSession(s)
		s.log.Info("session closed")
	}()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		s.mu.Lock()
		now := time.Now()
		if len(s.pipes) == 0 && s.ready == 0 && s.dialing == 0 && now.Sub(s.lastAnnounce) > IdleSessionTTL {
			s.mu.Unlock()
			s.log.Info("no announces for a while, closing session")
			return
		}
		if !s.looking && len(s.queue) == 0 && len(s.pipes) < s.b.opts.MaxPipesPerTorrent &&
			(s.lastLookup.IsZero() || now.Sub(s.lastLookup) > RelookupAfter) {
			s.looking = true
			s.lastLookup = now
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.lookup()
			}()
		}
		for len(s.queue) > 0 && s.dialing < MaxDialsPerTorrent &&
			len(s.pipes)+s.ready+s.dialing < s.b.opts.MaxPipesPerTorrent {
			fd := s.queue[0]
			s.queue = s.queue[1:]
			if t, ok := s.tried[fd.Addr]; ok && now.Before(t) {
				continue
			}
			if !s.b.reserve(s.ih, fd.Addr) {
				if s.b.globalFull() {
					s.queue = append([]peers.Found{fd}, s.queue...)
					break
				}
				continue // already piped for this infohash
			}
			s.tried[fd.Addr] = now.Add(RetryFailedAfter)
			s.dialing++
			id := s.browserID
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.attempt(fd, id)
			}()
		}
		s.mu.Unlock()
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		case <-tick.C:
		}
	}
}

func (s *session) lookup() {
	defer func() {
		s.mu.Lock()
		s.looking = false
		s.mu.Unlock()
		s.signal()
	}()
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()
	n := 0
	for fd := range s.b.opts.Finder.Lookup(ctx, s.ih) {
		n++
		s.log.Debug("peer found", "addr", fd.Addr, "source", fd.Source)
		s.mu.Lock()
		s.queue = append(s.queue, fd)
		s.found++
		s.mu.Unlock()
		s.signal()
	}
	if s.ctx.Err() == nil {
		s.log.Info("peer lookup done", "found", n)
	}
}

// attempt: TCP + handshake first; only then claim an offer and answer it.
func (s *session) attempt(fd peers.Found, browserID [20]byte) {
	log := s.log.With("peer", fd.Addr, "source", fd.Source)
	released := false
	release := func() {
		if !released {
			released = true
			s.b.release(s.ih, fd.Addr)
		}
	}
	defer release()
	defer s.signal()

	conn, err := s.b.opts.Dialer.Connect(s.ctx, fd.Addr, bt.Handshake{
		Reserved: bt.WebTorrentReserved,
		InfoHash: s.ih,
		PeerID:   browserID,
	})
	s.mu.Lock()
	s.dialing--
	if err == nil {
		s.ready++
	}
	s.mu.Unlock()
	if err != nil {
		if s.ctx.Err() == nil {
			log.Debug("peer unreachable", "err", err)
		}
		return
	}
	log = log.With("remote_peer_id", peerIDString(conn.Remote.PeerID))
	log.Debug("handshake ok, waiting for an offer", "encrypted", conn.Encrypted)

	offer, ok := s.takeOffer()
	s.mu.Lock()
	s.ready--
	s.mu.Unlock()
	if !ok {
		conn.Close()
		s.mu.Lock()
		delete(s.tried, fd.Addr) // healthy peer: may be tried again
		s.mu.Unlock()
		if s.ctx.Err() == nil {
			log.Debug("no offer from the browser in time, closing")
		}
		return
	}
	s.answerAndPipe(log, fd, conn, offer)
}

func (s *session) answerAndPipe(log *slog.Logger, fd peers.Found, conn *bt.Conn, offer wstracker.Offer) {
	var closeConn io.Closer = conn
	defer func() {
		if closeConn != nil {
			closeConn.Close()
		}
	}()
	actx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	peer, err := rtc.Answer(actx, s.b.api, offer.SDP)
	cancel()
	if err != nil {
		log.Warn("cannot answer the browser's offer", "err", err)
		return
	}
	defer peer.PC.Close()
	if err := s.conn.Send(wstracker.AnswerMessage(s.ih, conn.Remote.PeerID, offer.ID, peer.Answer)); err != nil {
		return
	}
	wctx, cancel := context.WithTimeout(s.ctx, DataChannelTimeout)
	dc, err := peer.WaitDataChannel(wctx)
	cancel()
	if err != nil {
		if s.ctx.Err() == nil {
			log.Info("browser did not open the data channel", "err", err)
		}
		return
	}
	p := pipe.New(dc, conn)
	closeConn = nil // the pipe owns it now
	e := &pipeEntry{p: p, addr: fd.Addr, source: fd.Source, peerID: conn.Remote.PeerID, encrypted: conn.Encrypted, since: time.Now()}
	s.mu.Lock()
	s.pipes[p] = e
	n := len(s.pipes)
	s.mu.Unlock()
	log.Info("pipe open", "encrypted", conn.Encrypted, "pipes", n)

	err = p.Run(s.ctx, conn.Remote, s.ih, s.b.opts.Limits)

	s.mu.Lock()
	delete(s.pipes, p)
	delete(s.tried, fd.Addr)
	s.tried[fd.Addr] = time.Now().Add(30 * time.Second)
	n = len(s.pipes)
	s.mu.Unlock()
	attrs := []any{"up", p.Up.Load(), "down", p.Down.Load(), "duration", time.Since(e.since).Round(time.Second), "pipes", n}
	if err != nil && s.ctx.Err() == nil {
		attrs = append(attrs, "err", err)
	}
	log.Info("pipe closed", attrs...)
}

// peerIDString shows the client prefix of a peer_id (e.g. -qB4650-).
func peerIDString(id [20]byte) string {
	out := make([]byte, 0, 20)
	for _, c := range id[:8] {
		if c >= 0x20 && c < 0x7f {
			out = append(out, c)
		} else {
			out = append(out, '.')
		}
	}
	return string(out) + "…"
}

// ---------------------------------------------------------------- status

// PipeStatus describes one pipe.
type PipeStatus struct {
	Peer      string `json:"peer"`
	Source    string `json:"source"`
	Client    string `json:"client"`
	Encrypted bool   `json:"encrypted"`
	Up        int64  `json:"up"`
	Down      int64  `json:"down"`
	Seconds   int64  `json:"seconds"`
}

// SessionStatus describes one (browser, infohash).
type SessionStatus struct {
	InfoHash   string       `json:"infohash"`
	Conn       uint64       `json:"conn"`
	Origin     string       `json:"origin"`
	Found      int          `json:"found"`
	Queued     int          `json:"queued"`
	Dialing    int          `json:"dialing"`
	Ready      int          `json:"ready"`
	LiveOffers int          `json:"liveOffers"`
	Up         int64        `json:"up"`
	Down       int64        `json:"down"`
	Pipes      []PipeStatus `json:"pipes"`
}

// Status is a snapshot for GET /status.
func (b *Bridge) Status() []SessionStatus {
	b.mu.Lock()
	ss := make([]*session, 0, len(b.sessions))
	for _, s := range b.sessions {
		ss = append(ss, s)
	}
	b.mu.Unlock()
	out := []SessionStatus{}
	for _, s := range ss {
		s.mu.Lock()
		s.expireOffersLocked(time.Now())
		st := SessionStatus{
			InfoHash: hexID(s.ih), Conn: s.key.conn, Origin: s.conn.Origin, Found: s.found,
			Queued: len(s.queue), Dialing: s.dialing, Ready: s.ready, LiveOffers: len(s.offers),
			Pipes: []PipeStatus{},
		}
		for _, e := range s.pipes {
			ps := PipeStatus{
				Peer: e.addr.String(), Source: e.source, Client: peerIDString(e.peerID), Encrypted: e.encrypted,
				Up: e.p.Up.Load(), Down: e.p.Down.Load(), Seconds: int64(time.Since(e.since).Seconds()),
			}
			st.Up += ps.Up
			st.Down += ps.Down
			st.Pipes = append(st.Pipes, ps)
		}
		s.mu.Unlock()
		sort.Slice(st.Pipes, func(i, j int) bool { return st.Pipes[i].Peer < st.Pipes[j].Peer })
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].InfoHash != out[j].InfoHash {
			return out[i].InfoHash < out[j].InfoHash
		}
		return out[i].Conn < out[j].Conn
	})
	return out
}
