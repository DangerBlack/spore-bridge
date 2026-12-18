package binstr

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAll256Bytes(t *testing.T) {
	b := make([]byte, 256)
	for i := range b {
		b[i] = byte(i)
	}
	s := Encode(b)
	// Through JSON, as on the wire.
	j, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var back string
	if err := json.Unmarshal(j, &back); err != nil {
		t.Fatal(err)
	}
	got, err := Decode(back)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(b) {
		t.Fatalf("round trip mismatch:\n got %x\nwant %x", got, b)
	}
	// Bytes ≥ 128 must become two-byte UTF-8 sequences, not raw bytes.
	if len(s) != 128+2*128 {
		t.Fatalf("encoded length %d, want %d (latin1 → UTF-8)", len(s), 384)
	}
}

// A string as JSON.stringify writes it, captured from WebTorrent: the
// info_hash of a test torrent, bytes c3 a9 … (é etc.).
func TestDecodeFromJSONText(t *testing.T) {
	// "\u00ff\u0000ab" as JS would send it.
	var s string
	if err := json.Unmarshal([]byte(`"\u00ff\u0000ab\u0080"`), &s); err != nil {
		t.Fatal(err)
	}
	got, err := Decode(s)
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte{0xff, 0x00, 'a', 'b', 0x80}; string(got) != string(want) {
		t.Fatalf("got %x want %x", got, want)
	}
}

func TestDecodeRejectsWideRunes(t *testing.T) {
	if _, err := Decode("abc\u0100"); err == nil {
		t.Fatal("rune U+0100 accepted")
	}
	if _, err := Decode("€"); err == nil {
		t.Fatal("rune € accepted")
	}
}

func TestDecodeIDLength(t *testing.T) {
	for _, n := range []int{0, 19, 21, 40} {
		if _, err := DecodeID(strings.Repeat("a", n)); err == nil {
			t.Fatalf("length %d accepted", n)
		}
	}
	var id [20]byte
	for i := range id {
		id[i] = byte(0xec + i)
	}
	got, err := DecodeID(EncodeID(id))
	if err != nil || got != id {
		t.Fatalf("got %x, %v", got, err)
	}
}

func TestStringConversionWouldBreak(t *testing.T) {
	// Documents the bug this package prevents.
	raw := string([]byte{0xff})
	j, _ := json.Marshal(raw)
	var back string
	_ = json.Unmarshal(j, &back)
	if _, err := Decode(back); err == nil {
		t.Fatal("expected direct string(b) conversion to corrupt byte 0xff")
	}
}
