// Package peers finds remote peers for an infohash: static peers, UDP/HTTP
// trackers and the DHT. It never announces to the DHT; it announces to
// trackers with the configured port (which the bridge does not listen on) and
// sends event=stopped on Close.
package peers

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/anacrolix/dht/v2"
	alog "github.com/anacrolix/log"
	"github.com/anacrolix/torrent/tracker"
)

// Found is one candidate remote peer.
type Found struct {
	Addr   netip.AddrPort
	Source string // "static", "dht" or the tracker URL
}

// Options configure a Finder.
type Options struct {
	Trackers     []string
	DHT          bool
	StaticPeers  []netip.AddrPort
	AnnouncePort int
	Log          *slog.Logger
	// TrackerTimeout bounds one announce (default 15 s).
	TrackerTimeout time.Duration
	// DHTTimeout bounds one DHT traversal (default 30 s).
	DHTTimeout time.Duration
}

// Finder looks peers up.
type Finder struct {
	opts   Options
	log    *slog.Logger
	peerID [20]byte // the bridge's own id, used only towards trackers
	key    int32
	dht    *dht.Server

	mu        sync.Mutex
	announced map[announceKey]bool
}

type announceKey struct {
	tracker  string
	infoHash [20]byte
}

// New starts the DHT (if enabled) in the background.
func New(opts Options) (*Finder, error) {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.TrackerTimeout <= 0 {
		opts.TrackerTimeout = 15 * time.Second
	}
	if opts.DHTTimeout <= 0 {
		opts.DHTTimeout = 30 * time.Second
	}
	f := &Finder{opts: opts, log: opts.Log, announced: map[announceKey]bool{}}
	copy(f.peerID[:], "-SB0001-")
	rand.Read(f.peerID[8:])
	var k [4]byte
	rand.Read(k[:])
	f.key = int32(binary.BigEndian.Uint32(k[:]))
	if opts.DHT {
		cfg := dht.NewDefaultServerConfig()
		cfg.Logger = alog.Default.WithFilterLevel(alog.Warning)
		s, err := dht.NewServer(cfg)
		if err != nil {
			return nil, fmt.Errorf("starting DHT: %w (set \"dht\": false to run without it)", err)
		}
		f.dht = s
		go s.TableMaintainer() // bootstraps, then keeps the table fresh; exits on Close
	}
	return f, nil
}

// Lookup asks every source once. Results are deduplicated within the lookup.
// The channel is closed when every source is done or ctx ends.
func (f *Finder) Lookup(ctx context.Context, infoHash [20]byte) <-chan Found {
	out := make(chan Found, 64)
	raw := make(chan Found, 64)
	var wg sync.WaitGroup
	emit := func(fd Found) bool {
		select {
		case raw <- fd:
			return true
		case <-ctx.Done():
			return false
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, a := range f.opts.StaticPeers {
			if !emit(Found{Addr: a, Source: "static"}) {
				return
			}
		}
	}()
	for _, tr := range f.opts.Trackers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.announce(ctx, tr, infoHash, emit)
		}()
	}
	if f.dht != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.dhtLookup(ctx, infoHash, emit)
		}()
	}
	go func() {
		wg.Wait()
		close(raw)
	}()
	go func() {
		defer close(out)
		seen := map[netip.AddrPort]bool{}
		for fd := range raw {
			if !usable(fd.Addr) || seen[fd.Addr] {
				continue
			}
			seen[fd.Addr] = true
			select {
			case out <- fd:
			case <-ctx.Done():
				for range raw { // drain so producers exit
				}
				return
			}
		}
	}()
	return out
}

func usable(a netip.AddrPort) bool {
	ip := a.Addr()
	return a.IsValid() && a.Port() != 0 && !ip.IsUnspecified() && !ip.IsMulticast()
}

func (f *Finder) announce(ctx context.Context, url string, infoHash [20]byte, emit func(Found) bool) {
	key := announceKey{url, infoHash}
	f.mu.Lock()
	event := tracker.None
	if !f.announced[key] {
		event = tracker.Started
	}
	f.mu.Unlock()
	resp, err := f.doAnnounce(ctx, url, infoHash, event)
	if err != nil {
		if ctx.Err() == nil {
			f.log.Debug("tracker announce failed", "tracker", url, "infohash", hex.EncodeToString(infoHash[:]), "err", err)
		}
		return
	}
	f.mu.Lock()
	f.announced[key] = true
	f.mu.Unlock()
	f.log.Debug("tracker answered", "tracker", url, "infohash", hex.EncodeToString(infoHash[:]), "peers", len(resp.Peers), "seeders", resp.Seeders, "leechers", resp.Leechers)
	for _, p := range resp.Peers {
		ap, ok := p.ToNetipAddrPort()
		if !ok {
			continue
		}
		if !emit(Found{Addr: netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), Source: url}) {
			return
		}
	}
}

func (f *Finder) doAnnounce(ctx context.Context, url string, infoHash [20]byte, event tracker.AnnounceEvent) (tracker.AnnounceResponse, error) {
	cl, err := tracker.NewClient(url, tracker.NewClientOpts{Slogger: f.log.With("tracker", url)})
	if err != nil {
		return tracker.AnnounceResponse{}, err
	}
	defer cl.Close()
	ctx, cancel := context.WithTimeout(ctx, f.opts.TrackerTimeout)
	defer cancel()
	return cl.Announce(ctx, tracker.AnnounceRequest{
		InfoHash: infoHash,
		PeerId:   f.peerID,
		Left:     1 << 40, // unknown: the bridge never has the data
		Event:    event,
		Key:      f.key,
		NumWant:  200,
		Port:     uint16(f.opts.AnnouncePort),
	}, tracker.AnnounceOpt{})
}

func (f *Finder) dhtLookup(ctx context.Context, infoHash [20]byte, emit func(Found) bool) {
	a, err := f.dht.AnnounceTraversal(infoHash) // no AnnouncePeer option: lookup only
	if err != nil {
		f.log.Debug("DHT lookup failed", "err", err)
		return
	}
	defer a.Close()
	timer := time.NewTimer(f.opts.DHTTimeout)
	defer timer.Stop()
	for {
		select {
		case pv, ok := <-a.Peers:
			if !ok {
				return
			}
			for _, p := range pv.Peers {
				ap, ok := netip.AddrFromSlice(p.IP)
				if !ok {
					continue
				}
				if !emit(Found{Addr: netip.AddrPortFrom(ap.Unmap(), uint16(p.Port)), Source: "dht"}) {
					return
				}
			}
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// Close sends event=stopped to every tracker announced to (bounded by ctx)
// and stops the DHT.
func (f *Finder) Close(ctx context.Context) {
	f.mu.Lock()
	keys := make([]announceKey, 0, len(f.announced))
	for k := range f.announced {
		keys = append(keys, k)
	}
	f.announced = map[announceKey]bool{}
	f.mu.Unlock()
	var wg sync.WaitGroup
	for _, k := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.doAnnounce(ctx, k.tracker, k.infoHash, tracker.Stopped); err != nil {
				f.log.Debug("stopped announce failed", "tracker", k.tracker, "err", err)
			}
		}()
	}
	wg.Wait()
	if f.dht != nil {
		f.dht.Close()
	}
}

// DHTNodes reports the DHT routing table size (0 without DHT).
func (f *Finder) DHTNodes() int {
	if f.dht == nil {
		return 0
	}
	return f.dht.Stats().GoodNodes
}
