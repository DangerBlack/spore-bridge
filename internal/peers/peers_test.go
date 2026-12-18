package peers

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/DangerBlack/spore-bridge/internal/testutil/udptracker"
)

func TestLookupStaticAndTracker(t *testing.T) {
	trPeers := []netip.AddrPort{
		netip.MustParseAddrPort("10.0.0.1:6881"),
		netip.MustParseAddrPort("127.0.0.1:7000"), // also static: must be deduplicated
	}
	tr, err := udptracker.Start(trPeers)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	f, err := New(Options{
		Trackers:     []string{tr.URL()},
		StaticPeers:  []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:7000")},
		AnnouncePort: 6999,
	})
	if err != nil {
		t.Fatal(err)
	}
	ih := [20]byte{1, 2, 3}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := map[netip.AddrPort]string{}
	n := 0
	for fd := range f.Lookup(ctx, ih) {
		got[fd.Addr] = fd.Source
		n++
	}
	if n != 2 || len(got) != 2 {
		t.Fatalf("got %d results %v, want the 2 distinct peers", n, got)
	}
	if got[netip.MustParseAddrPort("10.0.0.1:6881")] != tr.URL() {
		t.Fatalf("tracker peer missing: %v", got)
	}
	// Second lookup: no "started" again.
	for range f.Lookup(ctx, ih) {
	}
	f.Close(ctx)
	ev := tr.Events()
	if len(ev) != 3 || ev[0].Event != 2 || ev[1].Event != 0 || ev[2].Event != 3 {
		t.Fatalf("events %+v, want started, none, stopped", ev)
	}
	if ev[0].Port != 6999 || ev[0].InfoHash != ih {
		t.Fatalf("announce %+v", ev[0])
	}
}
