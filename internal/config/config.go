// Package config reads and validates spore-bridge.config.json.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

// Listen is where the WebSocket tracker listens. Host must be loopback.
type Listen struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// Config is the whole configuration file.
type Config struct {
	Listen             Listen   `json:"listen"`
	Trackers           []string `json:"trackers"`
	DHT                bool     `json:"dht"`
	StaticPeers        []string `json:"staticPeers"`
	AnnouncePort       int      `json:"announcePort"`
	MaxPipesPerTorrent int      `json:"maxPipesPerTorrent"`
	MaxPipesTotal      int      `json:"maxPipesTotal"`
	ConnectTimeoutMs   int      `json:"connectTimeoutMs"`
	UploadLimitKBps    *int     `json:"uploadLimitKBps"`
	DownloadLimitKBps  *int     `json:"downloadLimitKBps"`
	LogLevel           string   `json:"logLevel"`
	// Encryption: "prefer" (plaintext first, MSE/PE if the peer drops it),
	// "require" (MSE/PE only) or "disable" (plaintext only).
	Encryption string `json:"encryption"`
	// TLS serves wss:// (and https://) on the same port as ws://, so that
	// https:// pages can reach the bridge. CertFile/KeyFile empty means a
	// self-signed certificate generated once in the user config directory.
	TLS      bool   `json:"tls"`
	CertFile string `json:"certFile"`
	KeyFile  string `json:"keyFile"`
}

// DefaultTrackers are public UDP trackers asked for peers for every infohash.
var DefaultTrackers = []string{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://tracker.torrent.eu.org:451/announce",
	"udp://exodus.desync.com:6969/announce",
	"udp://open.demonii.com:1337/announce",
}

// Default returns the configuration used when there is no file.
func Default() Config {
	return Config{
		Listen:             Listen{Host: "127.0.0.1", Port: 8000},
		Trackers:           append([]string(nil), DefaultTrackers...),
		DHT:                true,
		StaticPeers:        []string{},
		AnnouncePort:       6881,
		MaxPipesPerTorrent: 20,
		MaxPipesTotal:      60,
		ConnectTimeoutMs:   5000,
		LogLevel:           "info",
		Encryption:         "prefer",
		TLS:                true,
	}
}

// Load reads path on top of the defaults. If path is "" or does not exist and
// mustExist is false, the defaults are returned.
func Load(path string, mustExist bool) (Config, error) {
	c := Default()
	if path == "" {
		return c, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !mustExist {
			return c, nil
		}
		return c, fmt.Errorf("cannot read config file %s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("config file %s is not valid: %w (check the field names against the README)", path, err)
	}
	return c, nil
}

// Validate checks every field and says what to fix.
func (c *Config) Validate() error {
	var errs []error
	if !IsLoopbackHost(c.Listen.Host) {
		errs = append(errs, fmt.Errorf("listen.host is %q: spore-bridge only listens on loopback; use \"127.0.0.1\", \"::1\" or \"localhost\"", c.Listen.Host))
	}
	if c.Listen.Port < 0 || c.Listen.Port > 65535 {
		errs = append(errs, fmt.Errorf("listen.port %d is out of range 0–65535", c.Listen.Port))
	}
	for _, t := range c.Trackers {
		u, err := url.Parse(t)
		if err != nil || u.Host == "" {
			errs = append(errs, fmt.Errorf("tracker %q is not a valid URL", t))
			continue
		}
		switch u.Scheme {
		case "udp", "udp4", "udp6", "http", "https":
		default:
			errs = append(errs, fmt.Errorf("tracker %q: scheme %q is not supported (use udp://, http:// or https://)", t, u.Scheme))
		}
	}
	for _, p := range c.StaticPeers {
		if _, err := ParsePeer(p); err != nil {
			errs = append(errs, fmt.Errorf("staticPeers: %w", err))
		}
	}
	if c.AnnouncePort < 1 || c.AnnouncePort > 65535 {
		errs = append(errs, fmt.Errorf("announcePort %d is out of range 1–65535", c.AnnouncePort))
	}
	if c.MaxPipesPerTorrent < 1 {
		errs = append(errs, fmt.Errorf("maxPipesPerTorrent must be at least 1, got %d", c.MaxPipesPerTorrent))
	}
	if c.MaxPipesTotal < 1 {
		errs = append(errs, fmt.Errorf("maxPipesTotal must be at least 1, got %d", c.MaxPipesTotal))
	}
	if c.ConnectTimeoutMs < 100 {
		errs = append(errs, fmt.Errorf("connectTimeoutMs must be at least 100, got %d", c.ConnectTimeoutMs))
	}
	for name, v := range map[string]*int{"uploadLimitKBps": c.UploadLimitKBps, "downloadLimitKBps": c.DownloadLimitKBps} {
		if v != nil && *v < 1 {
			errs = append(errs, fmt.Errorf("%s must be null (no limit) or at least 1, got %d", name, *v))
		}
	}
	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("logLevel %q: use debug, info, warn or error", c.LogLevel))
	}
	switch c.Encryption {
	case "prefer", "require", "disable":
	default:
		errs = append(errs, fmt.Errorf("encryption %q: use prefer, require or disable", c.Encryption))
	}
	if (c.CertFile == "") != (c.KeyFile == "") {
		errs = append(errs, errors.New("certFile and keyFile go together: set both (e.g. a pair made with mkcert) or neither (a self-signed certificate is generated)"))
	}
	return errors.Join(errs...)
}

// IsLoopbackHost reports whether host is a loopback IP or "localhost".
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// ParsePeer parses "IP:port" (IPv6 as "[::1]:6881").
func ParsePeer(s string) (netip.AddrPort, error) {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return ap, fmt.Errorf("%q is not IP:port (IPv6 as [addr]:port): %v", s, err)
	}
	if ap.Port() == 0 {
		return ap, fmt.Errorf("%q has port 0", s)
	}
	return ap, nil
}

// ListenAddr is host:port for net.Listen.
func (c *Config) ListenAddr() string {
	host := c.Listen.Host
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), fmt.Sprint(c.Listen.Port))
}
