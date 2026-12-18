// Package binstr converts between raw bytes and the "binary strings" that
// WebTorrent puts in its tracker JSON.
//
// In JavaScript each byte becomes a character with code 0–255 and
// JSON.stringify writes it as UTF-8. In Go, string(b) would keep the raw bytes
// (invalid UTF-8 above 127) and encoding/json would then replace them with
// U+FFFD. Every 20-byte field (info_hash, peer_id, offer_id, to_peer_id) must
// go through this package.
package binstr

import "fmt"

// IDLen is the length of info_hash, peer_id and offer_id.
const IDLen = 20

// Encode maps each byte to the rune with the same value (latin1 → UTF-8).
func Encode(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// Decode maps each rune back to a byte. A rune ≥ 256 is an error: the string
// was not produced by a binary-string encoder.
func Decode(s string) ([]byte, error) {
	out := make([]byte, 0, len(s))
	for i, r := range s {
		if r > 0xff {
			return nil, fmt.Errorf("binary string: character %q at byte offset %d is above U+00FF", r, i)
		}
		out = append(out, byte(r))
	}
	return out, nil
}

// DecodeID decodes a 20-byte identifier (info_hash, peer_id, offer_id).
func DecodeID(s string) ([20]byte, error) {
	var id [20]byte
	b, err := Decode(s)
	if err != nil {
		return id, err
	}
	if len(b) != IDLen {
		return id, fmt.Errorf("binary string: want %d bytes, got %d", IDLen, len(b))
	}
	copy(id[:], b)
	return id, nil
}

// EncodeID encodes a 20-byte identifier.
func EncodeID(id [20]byte) string { return Encode(id[:]) }
