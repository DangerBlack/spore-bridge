package bridge

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"

	"github.com/DangerBlack/spore-bridge/internal/binstr"
	"github.com/DangerBlack/spore-bridge/internal/bt"
	"github.com/DangerBlack/spore-bridge/internal/peers"
	"github.com/DangerBlack/spore-bridge/internal/rtc"
	"github.com/DangerBlack/spore-bridge/internal/wstracker"
)

type staticFinder []netip.AddrPort

func (f staticFinder) Lookup(ctx context.Context, _ [20]byte) <-chan peers.Found {
	ch := make(chan peers.Found, len(f))
	for _, a := range f {
		ch <- peers.Found{Addr: a, Source: "test"}
	}
	close(ch)
	return ch
}

func fill(b byte) (id [20]byte) {
	for i := range id {
		id[i] = b
	}
	return
}

// btPeer is a fake remote peer. It answers with infoHash and peerID, records
// the handshake it received, then echoes what follows into got.
type btPeer struct {
	addr     netip.AddrPort
	received chan bt.Handshake
	got      chan []byte
}

func startPeer(t *testing.T, infoHash, peerID [20]byte, silent bool) *btPeer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &btPeer{addr: netip.MustParseAddrPort(ln.Addr().String()), received: make(chan bt.Handshake, 4), got: make(chan []byte, 16)}
	var conns sync.WaitGroup
	t.Cleanup(func() { ln.Close(); conns.Wait() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer conns.Done()
				defer c.Close()
				stop := context.AfterFunc(t.Context(), func() { c.Close() })
				defer stop()
				h, err := bt.Read(c)
				if err != nil {
					return
				}
				p.received <- h
				if silent {
					io.Copy(io.Discard, c)
					return
				}
				c.Write(bt.Handshake{InfoHash: infoHash, PeerID: peerID}.Marshal())
				buf := make([]byte, 1024)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						p.got <- append([]byte(nil), buf[:n]...)
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return p
}

type fakeBrowser struct {
	pcs map[[20]byte]*webrtc.PeerConnection
	dcs map[[20]byte]chan io.ReadWriteCloser
	msg string
}

// newBrowser creates n non-trickle offers with pion, as WebTorrent would.
func newBrowser(t *testing.T, n int, infoHash, peerID [20]byte) *fakeBrowser {
	t.Helper()
	api := rtc.NewAPI()
	fb := &fakeBrowser{pcs: map[[20]byte]*webrtc.PeerConnection{}, dcs: map[[20]byte]chan io.ReadWriteCloser{}}
	type offer struct {
		Offer   webrtc.SessionDescription `json:"offer"`
		OfferID string                    `json:"offer_id"`
	}
	var offers []offer
	for i := range n {
		pc, err := api.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pc.Close() })
		dc, err := pc.CreateDataChannel("webtorrent", nil)
		if err != nil {
			t.Fatal(err)
		}
		id := fill(byte(0x90 + i))
		ch := make(chan io.ReadWriteCloser, 1)
		dc.OnOpen(func() {
			raw, err := dc.Detach()
			if err == nil {
				ch <- raw
			}
		})
		o, _ := pc.CreateOffer(nil)
		gathered := webrtc.GatheringCompletePromise(pc)
		pc.SetLocalDescription(o)
		<-gathered
		fb.pcs[id], fb.dcs[id] = pc, ch
		offers = append(offers, offer{*pc.LocalDescription(), binstr.EncodeID(id)})
	}
	b, _ := json.Marshal(map[string]any{
		"action": "announce", "event": "started", "numwant": n,
		"info_hash": binstr.EncodeID(infoHash), "peer_id": binstr.EncodeID(peerID),
		"offers": offers,
	})
	fb.msg = string(b)
	return fb
}

type rig struct {
	ws   *websocket.Conn
	br   *Bridge
	msgs chan map[string]any
}

func startBridge(t *testing.T, addrs ...netip.AddrPort) *rig {
	t.Helper()
	br := New(Options{
		Finder:             staticFinder(addrs),
		Dialer:             &bt.Dialer{Timeout: 300 * time.Millisecond, Encryption: bt.Disable},
		MaxPipesPerTorrent: 10,
		MaxPipesTotal:      10,
	})
	srv := &wstracker.Server{H: br, Log: br.log}
	hs := httptest.NewServer(srv)
	ctx, cancel := context.WithCancel(context.Background())
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(hs.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{ws: ws, br: br, msgs: make(chan map[string]any, 32)}
	go func() {
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				close(r.msgs)
				return
			}
			var m map[string]any
			json.Unmarshal(data, &m)
			r.msgs <- m
		}
	}()
	t.Cleanup(func() {
		cancel()
		ws.CloseNow()
		srv.Close()
		br.Close()
		srv.Wait()
		hs.Close()
	})
	return r
}

func (r *rig) answers(wait time.Duration) []map[string]any {
	var out []map[string]any
	deadline := time.After(wait)
	for {
		select {
		case m, ok := <-r.msgs:
			if !ok {
				return out
			}
			if _, has := m["answer"]; has {
				out = append(out, m)
			}
		case <-deadline:
			return out
		}
	}
}

// Only a peer that completes the handshake for the right infohash gets an
// answer, and the answer carries that peer's id.
func TestAnswerOnlyAfterGoodHandshake(t *testing.T) {
	ih, browserID := fill(0xab), fill('B')
	good := startPeer(t, ih, fill('G'), false)
	wrong := startPeer(t, fill(0xcd), fill('W'), false)
	dead := startPeer(t, ih, fill('D'), true)
	closedLn, _ := net.Listen("tcp", "127.0.0.1:0")
	closedAddr := netip.MustParseAddrPort(closedLn.Addr().String())
	closedLn.Close()

	r := startBridge(t, dead.addr, wrong.addr, closedAddr, good.addr)
	fb := newBrowser(t, 3, ih, browserID)
	if err := r.ws.Write(context.Background(), websocket.MessageText, []byte(fb.msg)); err != nil {
		t.Fatal(err)
	}
	ans := r.answers(2 * time.Second)
	if len(ans) != 1 {
		t.Fatalf("got %d answers, want 1 (only the good peer): %v", len(ans), ans)
	}
	a := ans[0]
	pid, _ := binstr.DecodeID(a["peer_id"].(string))
	if pid != fill('G') {
		t.Fatalf("answer peer_id %q, want the good peer's", pid)
	}
	gotIH, _ := binstr.DecodeID(a["info_hash"].(string))
	if gotIH != ih {
		t.Fatal("answer info_hash mismatch")
	}

	// The handshake the remote saw was the browser's.
	h := <-good.received
	if h.PeerID != browserID || h.Reserved != bt.WebTorrentReserved || h.InfoHash != ih {
		t.Fatalf("remote got handshake %+v", h)
	}

	// Complete WebRTC and check the handshake swap on a real data channel.
	oid, _ := binstr.DecodeID(a["offer_id"].(string))
	pc := fb.pcs[oid]
	if pc == nil {
		t.Fatal("answer for an unknown offer_id")
	}
	sdp := a["answer"].(map[string]any)["sdp"].(string)
	// The answer must not reveal the machine's addresses: host candidates
	// are advertised under a .local name.
	if !strings.Contains(sdp, ".local") {
		t.Fatalf("answer has no mDNS candidate:\n%s", sdp)
	}
	addrs, _ := net.InterfaceAddrs()
	for _, ad := range addrs {
		if n, ok := ad.(*net.IPNet); ok && !n.IP.IsLoopback() && strings.Contains(sdp, " "+n.IP.String()+" ") {
			t.Fatalf("answer reveals interface address %s", n.IP)
		}
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
		t.Fatal(err)
	}
	var dc io.ReadWriteCloser
	select {
	case dc = <-fb.dcs[oid]:
	case <-time.After(10 * time.Second):
		t.Fatal("data channel did not open")
	}
	buf := make([]byte, 1<<16)
	n, err := dc.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	rh, err := bt.Parse(buf[:n])
	if err != nil || rh.PeerID != fill('G') {
		t.Fatalf("browser got %x / %v, want the remote's handshake", buf[:n], err)
	}
	dc.Write(bt.Handshake{Reserved: bt.WebTorrentReserved, InfoHash: ih, PeerID: browserID}.Marshal())
	dc.Write([]byte("\x00\x00\x00\x01\x02")) // interested
	select {
	case got := <-good.got:
		if string(got) != "\x00\x00\x00\x01\x02" {
			t.Fatalf("remote got %q: the browser's handshake must be swallowed", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("message did not reach the remote")
	}
	if st := r.br.Status(); len(st) != 1 || len(st[0].Pipes) != 1 {
		t.Fatalf("status %+v", st)
	}
	// Teardown: closing the data channel's PeerConnection closes the pipe.
	pc.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := r.br.Status()
		if len(st) == 1 && len(st[0].Pipes) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pipe still open after the browser left")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The same remote address is never piped twice for one infohash.
func TestNoDuplicatePeer(t *testing.T) {
	ih := fill(0x11)
	good := startPeer(t, ih, fill('G'), false)
	r := startBridge(t, good.addr, good.addr, good.addr)
	fb := newBrowser(t, 3, ih, fill('B'))
	r.ws.Write(context.Background(), websocket.MessageText, []byte(fb.msg))
	if ans := r.answers(1500 * time.Millisecond); len(ans) != 1 {
		t.Fatalf("got %d answers for one address, want 1", len(ans))
	}
}

// With no offers, a healthy peer is never answered (there is nothing to
// answer) and the scrape still replies.
func TestScrape(t *testing.T) {
	r := startBridge(t)
	var ih [20]byte
	ih[0] = 0xff
	msg, _ := json.Marshal(map[string]any{"action": "scrape", "info_hash": binstr.EncodeID(ih)})
	r.ws.Write(context.Background(), websocket.MessageText, msg)
	select {
	case m := <-r.msgs:
		files, _ := m["files"].(map[string]any)
		if m["action"] != "scrape" || files[binstr.EncodeID(ih)] == nil {
			t.Fatalf("scrape reply %v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no scrape reply")
	}
}
