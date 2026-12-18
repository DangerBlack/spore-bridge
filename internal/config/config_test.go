package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultIsValid(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestLoopbackRequired(t *testing.T) {
	for _, h := range []string{"0.0.0.0", "::", "192.168.1.2", "example.com", ""} {
		c := Default()
		c.Listen.Host = h
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("host %q: got %v, want loopback error", h, err)
		}
	}
	for _, h := range []string{"127.0.0.1", "::1", "[::1]", "localhost", "127.0.0.2"} {
		c := Default()
		c.Listen.Host = h
		if err := c.Validate(); err != nil {
			t.Errorf("host %q rejected: %v", h, err)
		}
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.json")
	os.WriteFile(p, []byte(`{"listen":{"host":"0.0.0.0","port":9000},"dht":false,"staticPeers":["127.0.0.1:6881"]}`), 0o600)
	c, err := Load(p, true)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen.Port != 9000 || c.DHT || c.MaxPipesTotal != 60 {
		t.Fatalf("unexpected %+v", c)
	}
	if err := c.Validate(); err == nil {
		t.Fatal("0.0.0.0 accepted")
	}
	os.WriteFile(p, []byte(`{"lisen":{}}`), 0o600)
	if _, err := Load(p, true); err == nil {
		t.Fatal("unknown field accepted")
	}
	if _, err := Load(filepath.Join(dir, "missing.json"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(dir, "missing.json"), true); err == nil {
		t.Fatal("missing explicit file accepted")
	}
}

func TestBadPeerAndTracker(t *testing.T) {
	c := Default()
	c.StaticPeers = []string{"1.2.3.4"}
	c.Trackers = []string{"wss://tracker.example"}
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "staticPeers") || !strings.Contains(err.Error(), "wss") {
		t.Fatalf("got %v", err)
	}
}
