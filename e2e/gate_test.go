//go:build e2e && gate

// Against the real gate: Spore served by `node tools/serve.mjs` from the
// Spore repository. Not run by default (it needs that server):
//
//	(cd ../spore && node tools/serve.mjs 8093) &
//	SPORE_GATE_URL=http://localhost:8093/ go test -tags e2e,gate -run Gate -v ./e2e/
//
// The site is seeded by a TCP-only client; the gate can only reach it through
// the bridge. The test passes when the bridge has carried the whole site to
// the gate, and saves a screenshot of the rendered page.
package e2e

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/chromedp/chromedp"

	"github.com/DangerBlack/spore-bridge/internal/peers"
)

func TestGate(t *testing.T) {
	gate := os.Getenv("SPORE_GATE_URL")
	if gate == "" {
		t.Skip("set SPORE_GATE_URL to the Spore gate (node tools/serve.mjs)")
	}
	dir := t.TempDir()
	site := filepath.Join(dir, "bridged-site")
	os.MkdirAll(site, 0o755)
	token := fmt.Sprintf("bridged-%d", time.Now().UnixNano())
	html := `<!doctype html><meta charset=utf-8><title>Bridged</title><h1>Hello through spore-bridge</h1><p id=token>` + token + `</p>`
	os.WriteFile(filepath.Join(site, "index.html"), []byte(html), 0o644)
	big := make([]byte, 600<<10) // a few pieces, so the transfer is visible
	for i := range big {
		big[i] = byte(i * 7)
	}
	os.WriteFile(filepath.Join(site, "data.bin"), big, 0o644)

	info := metainfo.Info{PieceLength: 64 << 10}
	if err := info.BuildFromFilePath(site); err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info)}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dir
	cfg.Seed, cfg.NoDHT, cfg.DisableUTP, cfg.DisableIPv6 = true, true, true, true
	cfg.DisableTrackers, cfg.DisableWebtorrent, cfg.DisableWebseeds, cfg.NoDefaultPortForwarding = true, true, true, true
	cfg.ListenHost = func(string) string { return "127.0.0.1" }
	cfg.ListenPort = 0
	cfg.Slogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	tor, _ := cl.AddTorrent(&mi)
	tor.VerifyDataContext(context.Background())
	if !tor.Seeding() {
		t.Fatal("seeder incomplete")
	}
	var addr netip.AddrPort
	for _, a := range cl.ListenAddrs() {
		if ta, ok := a.(*net.TCPAddr); ok {
			addr = netip.AddrPortFrom(ta.AddrPort().Addr().Unmap(), ta.AddrPort().Port())
		}
	}

	r := startBridge(t, peers.Options{StaticPeers: []netip.AddrPort{addr}, AnnouncePort: 6881})
	_, port, _ := net.SplitHostPort(r.wsURL[len("ws://"):])
	ih := mi.HashInfoBytes()
	// Exactly what a user does: append &tr=ws://localhost:<port> to the magnet.
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=bridged-site&tr=ws://localhost:%s", hex.EncodeToString(ih[:]), port)
	t.Logf("opening %s#%s", gate, magnet)

	ctx, cancel := newBrowser(t)
	defer cancel()
	if err := chromedp.Do(ctx, chromedp.Navigate(gate+"#"+url.PathEscape(magnet))); err != nil {
		t.Fatal(err)
	}
	total := info.TotalLength()
	waitForTimeout(t, 90*time.Second, "the gate to download the site through the bridge", func() bool {
		var down int64
		for _, s := range r.br.Status() {
			down += s.Down
		}
		st := tor.Stats()
		return down >= total || st.BytesWrittenData.Int64() >= total
	})
	time.Sleep(3 * time.Second) // let the gate render
	png, err := chromedp.Run(ctx, chromedp.FullScreenshot(90))
	if err == nil {
		out := filepath.Join(os.TempDir(), "spore-bridge-gate.png")
		os.WriteFile(out, png, 0o644)
		t.Logf("screenshot: %s", out)
	}
	st := tor.Stats()
	t.Logf("seeder uploaded %d bytes of %d", st.BytesWrittenData.Int64(), total)
}
