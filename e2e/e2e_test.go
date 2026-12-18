//go:build e2e

// End-to-end tests, all on loopback: a TCP-only seeder (anacrolix/torrent),
// the bridge, and headless Chrome running WebTorrent.
package e2e

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/chromedp/chromedp"

	"github.com/DangerBlack/spore-bridge/internal/bridge"
	"github.com/DangerBlack/spore-bridge/internal/bt"
	"github.com/DangerBlack/spore-bridge/internal/localtls"
	"github.com/DangerBlack/spore-bridge/internal/peers"
	"github.com/DangerBlack/spore-bridge/internal/testutil/udptracker"
	"github.com/DangerBlack/spore-bridge/internal/wstracker"
)

const page = `<!doctype html><meta charset=utf-8><title>e2e</title>
<script type="module">
import WebTorrent from './webtorrent.min.js'
window.result = null
window.warnings = []
const client = new WebTorrent()
client.on('error', e => { window.result = { error: String(e) } })
const magnet = new URLSearchParams(location.search).get('magnet')
const torrent = client.add(magnet, t => {
  const finish = async () => {
    const buf = await t.files[0].arrayBuffer()
    const h = new Uint8Array(await crypto.subtle.digest('SHA-256', buf))
    window.result = { sha: Array.from(h, b => b.toString(16).padStart(2, '0')).join(''), wires: t.wires.length }
  }
  if (t.done) finish(); else t.on('done', finish)
})
torrent.on('warning', e => window.warnings.push(String(e && e.message || e)))
</script>`

type seeder struct {
	addr     netip.AddrPort
	infoHash [20]byte
	name     string
	sha      string
	cl       *torrent.Client
}

// startSeeder seeds a random file from a TCP-only client on 127.0.0.1.
func startSeeder(t *testing.T, size int) *seeder {
	t.Helper()
	dir := t.TempDir()
	data := make([]byte, size)
	rand.Read(data)
	name := "payload.bin"
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)

	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info)}

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dir
	cfg.Seed = true
	cfg.NoDHT = true
	cfg.DisableUTP = true
	cfg.DisableIPv6 = true
	cfg.DisableTrackers = true
	cfg.DisableWebtorrent = true
	cfg.DisableWebseeds = true
	cfg.NoDefaultPortForwarding = true
	cfg.ListenHost = func(string) string { return "127.0.0.1" }
	cfg.ListenPort = 0
	cfg.Slogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	tor, err := cl.AddTorrent(&mi)
	if err != nil {
		t.Fatal(err)
	}
	if err := tor.VerifyDataContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !tor.Seeding() {
		t.Fatalf("seeder not seeding: %d/%d bytes", tor.BytesCompleted(), size)
	}
	var addr netip.AddrPort
	for _, a := range cl.ListenAddrs() {
		if ta, ok := a.(*net.TCPAddr); ok {
			addr = ta.AddrPort()
		}
	}
	if !addr.IsValid() {
		t.Fatal("seeder has no TCP listener")
	}
	return &seeder{addr: netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()), infoHash: mi.HashInfoBytes(), name: name, sha: hex.EncodeToString(sum[:]), cl: cl}
}

type rig struct {
	close   func()
	wsURL   string
	pageURL string
	// The same bridge port over TLS, and the test page over https://.
	wssURL       string
	httpsPageURL string
	cert         *localtls.Result
	br           *bridge.Bridge
	ws           *wstracker.Server
}

func startBridge(t *testing.T, opts peers.Options) *rig {
	t.Helper()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	opts.Log = log
	f, err := peers.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	br := bridge.New(bridge.Options{
		Finder:             f,
		Dialer:             &bt.Dialer{Timeout: 3 * time.Second, Encryption: bt.Prefer},
		MaxPipesPerTorrent: 20,
		MaxPipesTotal:      60,
		Log:                log,
	})
	ws := &wstracker.Server{H: br, Log: log}
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert, err := localtls.LoadOrCreate(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), true)
	if err != nil {
		t.Fatal(err)
	}
	ln := localtls.NewListener(inner, &tls.Config{Certificates: []tls.Certificate{cert.Cert}})
	srv := &http.Server{Handler: ws}
	go srv.Serve(ln)

	pages := http.NewServeMux()
	pages.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, page)
	})
	pages.Handle("/webtorrent.min.js", http.FileServer(http.Dir("testdata")))
	ps := httptest.NewServer(pages)
	pss := httptest.NewTLSServer(pages)

	var once sync.Once
	closeAll := func() {
		once.Do(func() {
			ps.Close()
			pss.Close()
			srv.Close()
			ws.Close()
			br.Close()
			ws.Wait()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			f.Close(ctx)
		})
	}
	t.Cleanup(closeAll)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return &rig{close: closeAll, wsURL: "ws://" + ln.Addr().String(), pageURL: ps.URL,
		wssURL: "wss://localhost:" + port, httpsPageURL: pss.URL, cert: cert, br: br, ws: ws}
}

func newBrowser(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	// The test certificates are self-signed: the flag stands in for the
	// one-time "accept the risk" click a user makes on https://localhost:8000.
	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.Flag("headless", "new"), chromedp.Flag("ignore-certificate-errors", true))
	actx, acancel := chromedp.NewExecAllocator(context.Background(), opts...)
	ctx, cancel := chromedp.NewContext(actx)
	return ctx, func() { cancel(); acancel() }
}

type result struct {
	Sha   string `json:"sha"`
	Wires int    `json:"wires"`
	Error string `json:"error"`
}

// download opens the page in a new headless Chrome, waits for the file and
// checks its hash. It returns a function that closes the browser.
func download(t *testing.T, r *rig, s *seeder, timeout time.Duration) (closeBrowser func()) {
	t.Helper()
	return downloadVia(t, r, s, r.pageURL, r.wsURL, timeout)
}

// downloadVia is download from pageURL with tracker trURL.
func downloadVia(t *testing.T, r *rig, s *seeder, pageURL, trURL string, timeout time.Duration) (closeBrowser func()) {
	t.Helper()
	ctx, cancel := newBrowser(t)
	t.Cleanup(cancel)
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=%s&tr=%s", hex.EncodeToString(s.infoHash[:]), s.name, url.QueryEscape(trURL))
	err := chromedp.Do(ctx, chromedp.Navigate(pageURL+"/?magnet="+url.QueryEscape(magnet)))
	var res *result
	if err == nil {
		res, err = chromedp.Run(ctx, chromedp.Poll[*result](`window.result`, chromedp.WithPollingTimeout(timeout), chromedp.WithPollingInterval(200*time.Millisecond)))
	}
	if err != nil {
		var st []bridge.SessionStatus = r.br.Status()
		t.Fatalf("browser: %v (bridge status: %+v)", err, st)
	}
	if res.Error != "" {
		t.Fatalf("webtorrent error: %s", res.Error)
	}
	if res.Sha != s.sha {
		t.Fatalf("downloaded file hash %s, want %s", res.Sha, s.sha)
	}
	t.Logf("downloaded %s through %d wire(s)", s.sha[:12], res.Wires)
	return cancel
}

func TestDownloadStaticPeer(t *testing.T) {
	s := startSeeder(t, 3<<20+12345)
	r := startBridge(t, peers.Options{StaticPeers: []netip.AddrPort{s.addr}, AnnouncePort: 6881})
	download(t, r, s, 60*time.Second)()
}

// The case of the public gate: an https:// page reaches the bridge over
// wss:// on the same port as ws://.
func TestDownloadFromHTTPSPage(t *testing.T) {
	s := startSeeder(t, 1<<20+3)
	r := startBridge(t, peers.Options{StaticPeers: []netip.AddrPort{s.addr}, AnnouncePort: 6881})
	downloadVia(t, r, s, r.httpsPageURL, r.wssURL, 60*time.Second)()
}

// WebTorrent skips ws:// trackers on https:// pages (bittorrent-tracker
// client.js): the bridge never even sees a connection. This is why the bridge
// serves wss://.
func TestHTTPSPageSkipsWS(t *testing.T) {
	r := startBridge(t, peers.Options{AnnouncePort: 6881})
	ctx, cancel := newBrowser(t)
	defer cancel()
	magnet := "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20) + "&tr=" + url.QueryEscape(r.wsURL)
	if err := chromedp.Do(ctx, chromedp.Navigate(r.httpsPageURL+"/?magnet="+url.QueryEscape(magnet))); err != nil {
		t.Fatal(err)
	}
	warn, err := chromedp.Run(ctx, chromedp.Poll[string](
		`window.warnings.find(w => w.includes('Unsupported tracker protocol: ws://'))`,
		chromedp.WithPollingTimeout(15*time.Second)))
	if err != nil {
		t.Fatalf("no 'Unsupported tracker protocol' warning from WebTorrent: %v", err)
	}
	t.Logf("WebTorrent: %s", warn)
	if got := len(r.br.Infohashes()); got != 0 {
		t.Fatalf("bridge saw %d torrents: WebTorrent no longer skips ws:// on https:// pages; the docs need updating", got)
	}
}

func TestDownloadViaUDPTracker(t *testing.T) {
	s := startSeeder(t, 1<<20+7)
	tr, err := udptracker.Start([]netip.AddrPort{s.addr})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	r := startBridge(t, peers.Options{Trackers: []string{tr.URL()}, AnnouncePort: 6999})
	download(t, r, s, 60*time.Second)()
	r.close()
	ev := tr.Events()
	if len(ev) != 2 || ev[0].Event != 2 || ev[1].Event != 3 || ev[0].Port != 6999 || ev[0].InfoHash != s.infoHash {
		t.Fatalf("tracker events %+v, want started then stopped on port 6999", ev)
	}
}

// Killing the seeder closes the data channel; closing the page closes the TCP
// connection; afterwards no goroutines remain.
func TestTeardown(t *testing.T) {
	before := runtime.NumGoroutine()
	func() {
		s := startSeeder(t, 1<<20)
		r := startBridge(t, peers.Options{StaticPeers: []netip.AddrPort{s.addr}, AnnouncePort: 6881})
		closeBrowser := download(t, r, s, 60*time.Second)
		defer closeBrowser()
		// The pipe stays open after the download (the browser keeps the wire).
		waitFor(t, "an open pipe", func() bool { return pipes(r) == 1 })
		s.cl.Close()
		waitFor(t, "pipe closed after the seeder died", func() bool { return pipes(r) == 0 })
		r.close()
	}()
	func() {
		s := startSeeder(t, 1<<20)
		r := startBridge(t, peers.Options{StaticPeers: []netip.AddrPort{s.addr}, AnnouncePort: 6881})
		closeBrowser := download(t, r, s, 60*time.Second)
		waitFor(t, "an open pipe", func() bool { return pipes(r) == 1 })
		waitFor(t, "seeder connected", func() bool { return seederPeers(s) == 1 })
		closeBrowser()
		waitFor(t, "pipe closed after the page closed", func() bool { return pipes(r) == 0 })
		waitFor(t, "seeder lost its TCP peer", func() bool { return seederPeers(s) == 0 })
		r.close()
		s.cl.Close()
	}()
	// Every bridge, seeder and browser is closed: only the test's own
	// goroutines (and a few runtime/HTTP idle ones) may remain.
	waitFor(t, "goroutines to drain", func() bool { return runtime.NumGoroutine() <= before+2 })
}

func seederPeers(s *seeder) int {
	n := 0
	for _, tor := range s.cl.Torrents() {
		n += len(tor.PeerConns())
	}
	return n
}

func pipes(r *rig) int {
	n := 0
	for _, s := range r.br.Status() {
		n += len(s.Pipes)
	}
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func waitForTimeout(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
