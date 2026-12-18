// Command spore-bridge is a local bridge between WebTorrent in the browser
// (WebRTC) and the classic BitTorrent swarm (TCP).
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/DangerBlack/spore-bridge/internal/bridge"
	"github.com/DangerBlack/spore-bridge/internal/bt"
	"github.com/DangerBlack/spore-bridge/internal/config"
	"github.com/DangerBlack/spore-bridge/internal/localtls"
	"github.com/DangerBlack/spore-bridge/internal/peers"
	"github.com/DangerBlack/spore-bridge/internal/pipe"
	"github.com/DangerBlack/spore-bridge/internal/wstracker"
)

const defaultConfig = "spore-bridge.config.json"

// version is set at release build time:
// go build -ldflags "-X main.version=v1.2.3" ./cmd/spore-bridge
var version = "dev"

func usage() {
	fmt.Fprintf(os.Stderr, `spore-bridge: lets WebTorrent in the browser download from classic BitTorrent peers.

Usage:
  spore-bridge start  [flags]   run the bridge until Ctrl-C
  spore-bridge status [flags]   show the running bridge's pipes and traffic
  spore-bridge version          print the version

Flags:
`)
	flag.PrintDefaults()
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "spore-bridge:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "start"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	if cmd == "version" || (len(args) == 1 && (args[0] == "-version" || args[0] == "--version")) {
		fmt.Println("spore-bridge", version)
		return nil
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.Usage = usage
	flag.CommandLine = fs
	cfgPath := fs.String("config", defaultConfig, "configuration file (missing default file = built-in defaults)")
	port := fs.Int("port", -1, "override listen.port")
	logLevel := fs.String("log-level", "", "override logLevel: debug, info, warn, error")
	noDHT := fs.Bool("no-dht", false, "disable the DHT")
	noTrackers := fs.Bool("no-trackers", false, "do not ask the configured trackers")
	noTLS := fs.Bool("no-tls", false, "serve ws:// only (no certificate; https:// gates cannot connect)")
	var staticPeers multiFlag
	fs.Var(&staticPeers, "peer", "extra static peer IP:port (repeatable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	explicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			explicit = true
		}
	})
	cfg, err := config.Load(*cfgPath, explicit)
	if err != nil {
		return err
	}
	if *port >= 0 {
		cfg.Listen.Port = *port
	}
	if *logLevel != "" {
		cfg.LogLevel = *logLevel
	}
	if *noDHT {
		cfg.DHT = false
	}
	if *noTrackers {
		cfg.Trackers = nil
	}
	if *noTLS {
		cfg.TLS = false
	}
	cfg.StaticPeers = append(cfg.StaticPeers, staticPeers...)
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}

	switch cmd {
	case "start":
		return start(cfg)
	case "status":
		return status(cfg)
	case "help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q: use start or status", cmd)
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	l.UnmarshalText([]byte(level))
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

func start(cfg config.Config) error {
	log := newLogger(cfg.LogLevel)
	slog.SetDefault(log)

	var static []netip.AddrPort
	for _, p := range cfg.StaticPeers {
		ap, _ := config.ParsePeer(p)
		static = append(static, ap)
	}
	var cert *localtls.Result
	if cfg.TLS {
		certFile, keyFile, generated := cfg.CertFile, cfg.KeyFile, false
		if certFile == "" {
			dir, err := localtls.DefaultDir()
			if err != nil {
				return err
			}
			certFile, keyFile, generated = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), true
		}
		var err error
		cert, err = localtls.LoadOrCreate(certFile, keyFile, generated)
		if err != nil {
			return err
		}
		if cert.Generated {
			log.Info("generated a self-signed certificate for localhost", "cert", cert.CertFile, "sha256", cert.SHA256, "expires", cert.NotAfter.Format(time.DateOnly))
		}
	}
	inner, err := net.Listen("tcp", cfg.ListenAddr())
	if err != nil {
		return fmt.Errorf("cannot listen on %s: %w (is another spore-bridge running? use -port to pick another port)", cfg.ListenAddr(), err)
	}
	var tlsConfig *tls.Config
	if cert != nil {
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{cert.Cert}, MinVersion: tls.VersionTLS12}
	}
	ln := localtls.NewListener(inner, tlsConfig) // ws:// and wss:// on one port

	finder, err := peers.New(peers.Options{
		Trackers:     cfg.Trackers,
		DHT:          cfg.DHT,
		StaticPeers:  static,
		AnnouncePort: cfg.AnnouncePort,
		Log:          log.With("component", "peers"),
	})
	if err != nil {
		ln.Close()
		return err
	}
	enc := map[string]bt.Encryption{"prefer": bt.Prefer, "require": bt.Require, "disable": bt.Disable}[cfg.Encryption]
	br := bridge.New(bridge.Options{
		Finder:             finder,
		Dialer:             &bt.Dialer{Timeout: time.Duration(cfg.ConnectTimeoutMs) * time.Millisecond, Encryption: enc},
		Limits:             pipe.Limits{Up: pipe.NewLimiter(cfg.UploadLimitKBps), Down: pipe.NewLimiter(cfg.DownloadLimitKBps)},
		MaxPipesPerTorrent: cfg.MaxPipesPerTorrent,
		MaxPipesTotal:      cfg.MaxPipesTotal,
		Log:                log,
	})
	ws := &wstracker.Server{H: br, Log: log.With("component", "ws")}
	mux := http.NewServeMux()
	mux.Handle("/", ws)
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		// Refuse DNS-rebinding: the Host must be a loopback name.
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if !config.IsLoopbackHost(host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"dhtNodes": finder.DHTNodes(), "sessions": br.Status()})
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	log.Info("spore-bridge listening", "version", version, "addr", ln.Addr().String(), "trackers", len(cfg.Trackers), "dht", cfg.DHT, "staticPeers", len(static))
	if cert != nil {
		fmt.Fprintf(os.Stderr, `
  From an https:// gate (e.g. dangerblack.github.io), append:  &tr=wss://localhost:%[1]s
    First time in each browser: open https://localhost:%[1]s and accept the certificate warning.
    Certificate SHA-256: %[2]s
  From an http:// gate (e.g. http://localhost:8080), append:   &tr=ws://localhost:%[1]s
  Status: http://localhost:%[1]s/status    Stop with Ctrl-C.

`, portStr, cert.SHA256)
	} else {
		fmt.Fprintf(os.Stderr, "\n  Append this to the magnet link:  &tr=ws://localhost:%[1]s\n  (TLS is off: https:// gates cannot reach the bridge)\n  Status: http://localhost:%[1]s/status    Stop with Ctrl-C.\n\n", portStr)
	}

	select {
	case <-ctx.Done():
	case err := <-errc:
		return fmt.Errorf("server stopped: %w", err)
	}
	stop()
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(sctx) // stops accepting; WebSockets are hijacked and not waited for
	ws.Close()         // ends the browsers' WebSockets
	br.Close()         // closes every session and pipe
	ws.Wait()
	finder.Close(sctx) // event=stopped to the trackers, DHT off
	log.Info("bye")
	return nil
}

func status(cfg config.Config) error {
	host := cfg.Listen.Host
	if host == "localhost" {
		host = "127.0.0.1"
	}
	url := fmt.Sprintf("http://%s/status", net.JoinHostPort(strings.Trim(host, "[]"), fmt.Sprint(cfg.Listen.Port)))
	cl := http.Client{Timeout: 3 * time.Second}
	resp, err := cl.Get(url)
	if err != nil {
		return fmt.Errorf("no bridge answering at %s: %w (is `spore-bridge start` running on this port?)", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s: %s %s", url, resp.Status, b)
	}
	var st struct {
		DHTNodes int                    `json:"dhtNodes"`
		Sessions []bridge.SessionStatus `json:"sessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return err
	}
	fmt.Printf("DHT nodes: %d   torrents: %d\n", st.DHTNodes, len(st.Sessions))
	for _, s := range st.Sessions {
		fmt.Printf("\n%s  (browser %d %s)\n  found %d  queued %d  dialing %d  ready %d  live offers %d  pipes %d  ↑ %s  ↓ %s\n",
			s.InfoHash, s.Conn, s.Origin, s.Found, s.Queued, s.Dialing, s.Ready, s.LiveOffers, len(s.Pipes), size(s.Up), size(s.Down))
		for _, p := range s.Pipes {
			enc := ""
			if p.Encrypted {
				enc = " MSE"
			}
			fmt.Printf("    %-24s %-12s ↑ %-9s ↓ %-9s %4ds  %s%s\n", p.Peer, p.Client, size(p.Up), size(p.Down), p.Seconds, p.Source, enc)
		}
	}
	return nil
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
