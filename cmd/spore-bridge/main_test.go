package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// listen.host must be loopback: startup fails before listening.
func TestStartRefusesNonLoopback(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(p, []byte(`{"listen":{"host":"0.0.0.0","port":0},"dht":false,"trackers":[]}`), 0o600)
	err := run([]string{"start", "-config", p})
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("got %v, want a loopback refusal", err)
	}
}

func TestUnknownCommand(t *testing.T) {
	if err := run([]string{"frobnicate", "-config", ""}); err == nil {
		t.Fatal("unknown command accepted")
	}
}
