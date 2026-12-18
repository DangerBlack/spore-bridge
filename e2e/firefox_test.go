//go:build e2e && firefox

// Firefox: the same download as TestDownloadStaticPeer, driven by headless
// Firefox from an http:// page. Passes when the bridge has carried the whole
// file to the browser.
//
//	go test -tags e2e,firefox -run Firefox -v ./e2e/
package e2e

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/DangerBlack/spore-bridge/internal/localtls"
	"github.com/DangerBlack/spore-bridge/internal/peers"
)

func TestFirefoxDownload(t *testing.T) {
	ff, err := exec.LookPath("firefox")
	if err != nil {
		t.Skip("firefox not installed")
	}
	const size = 1 << 20
	s := startSeeder(t, size)
	r := startBridge(t, peers.Options{StaticPeers: []netip.AddrPort{s.addr}, AnnouncePort: 6881})
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=%s&tr=%s", hex.EncodeToString(s.infoHash[:]), s.name, url.QueryEscape(r.wsURL))
	prof := t.TempDir()
	prefs := `user_pref("devtools.console.stdout.content", true);` + "\n" + os.Getenv("FIREFOX_PREFS")
	os.WriteFile(prof+"/user.js", []byte(prefs), 0o600)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ff, "--headless", "--no-remote", "--profile", prof, r.pageURL+"/?magnet="+url.QueryEscape(magnet))
	if testing.Verbose() {
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	waitForTimeout(t, 45*time.Second, "Firefox to download the file through the bridge", func() bool {
		var down int64
		for _, st := range r.br.Status() {
			down += st.Down
		}
		return down >= size
	})
}

// The public-gate case in Firefox: an https:// page, the bridge over wss://
// with its self-signed certificate accepted the way a user accepts it (an
// exception, here pre-seeded in cert_override.txt instead of clicked), and
// Firefox's default WebRTC settings.
func TestFirefoxHTTPSPage(t *testing.T) {
	ff, err := exec.LookPath("firefox")
	if err != nil {
		t.Skip("firefox not installed")
	}
	const size = 1 << 20
	s := startSeeder(t, size)
	r := startBridge(t, peers.Options{StaticPeers: []netip.AddrPort{s.addr}, AnnouncePort: 6881})

	// The test page over https with the same self-signed certificate (the
	// httptest one is a CA certificate, which Firefox never lets you accept).
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pages := http.NewServeMux()
	pages.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, page)
	})
	pages.Handle("/webtorrent.min.js", http.FileServer(http.Dir("testdata")))
	srv := &http.Server{Handler: pages}
	go srv.Serve(localtls.NewListener(inner, &tls.Config{Certificates: []tls.Certificate{r.cert.Cert}}))
	defer srv.Close()
	_, pagePort, _ := net.SplitHostPort(inner.Addr().String())
	_, bridgePort, _ := net.SplitHostPort(strings.TrimPrefix(r.wssURL, "wss://"))

	prof := t.TempDir()
	os.WriteFile(prof+"/user.js", []byte(`user_pref("devtools.console.stdout.content", true);`+"\n"), 0o600)
	var overrides strings.Builder
	overrides.WriteString("# PRIVATE FILE\n")
	for _, port := range []string{pagePort, bridgePort} {
		fmt.Fprintf(&overrides, "localhost:%s:\tOID.2.16.840.1.101.3.4.2.1\t%s\t\n", port, r.cert.SHA256)
	}
	os.WriteFile(prof+"/cert_override.txt", []byte(overrides.String()), 0o600)

	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=%s&tr=%s", hex.EncodeToString(s.infoHash[:]), s.name, url.QueryEscape(r.wssURL))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ff, "--headless", "--no-remote", "--profile", prof,
		"https://localhost:"+pagePort+"/?magnet="+url.QueryEscape(magnet))
	if testing.Verbose() {
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	waitForTimeout(t, 45*time.Second, "Firefox to download the file through the bridge over wss://", func() bool {
		var down int64
		for _, st := range r.br.Status() {
			down += st.Down
		}
		return down >= size
	})
}
