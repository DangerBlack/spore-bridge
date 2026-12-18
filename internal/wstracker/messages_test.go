package wstracker

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/DangerBlack/spore-bridge/internal/binstr"
)

// testdata/*.json were captured from WebTorrent 3.0.21 in Chrome 159 during the
// e2e run (public IPs in the SDP replaced with documentation addresses).
func TestParseCapturedAnnounce(t *testing.T) {
	data, err := os.ReadFile("testdata/announce-started.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	a := m.(*Announce)
	if got := hex.EncodeToString(a.InfoHash[:]); len(got) != 40 || got[:6] != "397f4b" {
		t.Fatalf("info_hash %s", got)
	}
	if string(a.PeerID[:8]) != "-WW0300-" {
		t.Fatalf("peer_id %q", a.PeerID)
	}
	if a.Event != "started" || a.Numwant != 5 || len(a.Offers) != 5 || a.Left != -1 {
		t.Fatalf("parsed %+v", a)
	}
	for _, o := range a.Offers {
		if !strings.HasPrefix(o.SDP, "v=0") || !strings.Contains(o.SDP, "webrtc-datachannel") {
			t.Fatalf("offer sdp %q", o.SDP[:40])
		}
	}
	if a.Offers[0].ID == a.Offers[1].ID {
		t.Fatal("offer ids collapsed")
	}

	data, _ = os.ReadFile("testdata/announce-completed.json")
	m, err = Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	c := m.(*Announce)
	if c.Event != "completed" || len(c.Offers) != 0 || c.InfoHash != a.InfoHash || c.Left != 0 {
		t.Fatalf("parsed %+v", c)
	}
}

func TestParseErrors(t *testing.T) {
	ih := binstr.Encode(make([]byte, 20))
	for name, msg := range map[string]string{
		"bad json":      `{`,
		"bad action":    `{"action":"nope"}`,
		"short ih":      `{"action":"announce","info_hash":"abc","peer_id":"` + ih + `"}`,
		"wide rune":     `{"action":"announce","info_hash":"` + strings.Repeat("€", 20) + `","peer_id":"` + ih + `"}`,
		"no peer_id":    `{"action":"announce","info_hash":"` + ih + `"}`,
		"bad offer_id":  `{"action":"announce","info_hash":"` + ih + `","peer_id":"` + ih + `","offers":[{"offer":{"type":"offer","sdp":"v=0"},"offer_id":"x"}]}`,
		"not an offer":  `{"action":"announce","info_hash":"` + ih + `","peer_id":"` + ih + `","offers":[{"offer":{"type":"answer","sdp":"v=0"},"offer_id":"` + ih + `"}]}`,
		"bad scrape ih": `{"action":"scrape","info_hash":["short"]}`,
	} {
		if _, err := Parse([]byte(msg)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseScrape(t *testing.T) {
	var a, b [20]byte
	a[0], b[19] = 0xff, 0x80
	for _, tc := range []struct {
		msg  string
		want int
	}{
		{`{"action":"scrape"}`, 0},
		{`{"action":"scrape","info_hash":` + q(binstr.EncodeID(a)) + `}`, 1},
		{`{"action":"scrape","info_hash":[` + q(binstr.EncodeID(a)) + `,` + q(binstr.EncodeID(b)) + `]}`, 2},
	} {
		m, err := Parse([]byte(tc.msg))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(m.(*Scrape).InfoHashes); got != tc.want {
			t.Fatalf("%s: %d infohashes", tc.msg, got)
		}
	}
}

func q(s string) string { b, _ := json.Marshal(s); return string(b) }

// Replies must round-trip through the JS client's view: binary strings with
// bytes ≥ 128 as single characters.
func TestReplies(t *testing.T) {
	var ih, pid, oid [20]byte
	for i := range ih {
		ih[i], pid[i], oid[i] = byte(0xe0+i), byte(i), byte(0x80+i)
	}
	var m map[string]any
	if err := json.Unmarshal(AnswerMessage(ih, pid, oid, "v=0\r\n"), &m); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string][20]byte{"info_hash": ih, "peer_id": pid, "offer_id": oid} {
		s := m[k].(string)
		if len([]rune(s)) != 20 {
			t.Fatalf("%s: %d characters, want 20", k, len([]rune(s)))
		}
		got, err := binstr.DecodeID(s)
		if err != nil || got != want {
			t.Fatalf("%s: %x %v", k, got, err)
		}
	}
	ans := m["answer"].(map[string]any)
	if m["action"] != "announce" || ans["type"] != "answer" || ans["sdp"] != "v=0\r\n" {
		t.Fatalf("answer %v", m)
	}
	if err := json.Unmarshal(AnnounceReply(ih, 10, 1, 2), &m); err != nil {
		t.Fatal(err)
	}
	if m["interval"] != 10.0 || m["complete"] != 1.0 || m["incomplete"] != 2.0 {
		t.Fatalf("announce reply %v", m)
	}
	var sc struct {
		Action string                  `json:"action"`
		Files  map[string]ScrapeCounts `json:"files"`
	}
	json.Unmarshal(ScrapeReply(map[[20]byte]ScrapeCounts{ih: {Complete: 3}}), &sc)
	if sc.Action != "scrape" || sc.Files[binstr.EncodeID(ih)].Complete != 3 {
		t.Fatalf("scrape reply %+v", sc)
	}
}
