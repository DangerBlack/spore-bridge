// Package wstracker is the WebSocket tracker the browser announces to. The
// protocol is the one of bittorrent-tracker (lib/server/parse-websocket.js and
// lib/client/websocket-tracker.js): when in doubt, that JS code is the spec.
package wstracker

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/DangerBlack/spore-bridge/internal/binstr"
)

// Offer is one WebRTC offer from the browser.
type Offer struct {
	ID  [20]byte
	SDP string
}

// Announce is a parsed announce.
type Announce struct {
	InfoHash [20]byte
	PeerID   [20]byte
	Event    string // "", "started", "stopped", "completed", "update"
	Numwant  int
	Left     float64 // may be Infinity in JS, sent as null
	Offers   []Offer
	// HasAnswer is true when the browser answers an offer from another peer.
	// The bridge never sends offers, so such messages are ignored.
	HasAnswer bool
}

// Scrape is a parsed scrape; empty InfoHashes means "all".
type Scrape struct {
	InfoHashes [][20]byte
}

type rawOffer struct {
	Offer struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	} `json:"offer"`
	OfferID string `json:"offer_id"`
}

type rawMessage struct {
	Action   string          `json:"action"`
	InfoHash json.RawMessage `json:"info_hash"`
	PeerID   *string         `json:"peer_id"`
	Event    string          `json:"event"`
	Numwant  json.RawMessage `json:"numwant"`
	Left     json.RawMessage `json:"left"`
	Offers   []rawOffer      `json:"offers"`
	Answer   json.RawMessage `json:"answer"`
}

// Parse parses one message from the browser. It returns *Announce or *Scrape.
func Parse(data []byte) (any, error) {
	var m rawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	switch m.Action {
	case "announce":
		var s string
		if err := json.Unmarshal(m.InfoHash, &s); err != nil {
			return nil, errors.New("invalid info_hash")
		}
		ih, err := binstr.DecodeID(s)
		if err != nil {
			return nil, fmt.Errorf("invalid info_hash: %w", err)
		}
		if m.PeerID == nil {
			return nil, errors.New("invalid peer_id: missing")
		}
		pid, err := binstr.DecodeID(*m.PeerID)
		if err != nil {
			return nil, fmt.Errorf("invalid peer_id: %w", err)
		}
		a := &Announce{InfoHash: ih, PeerID: pid, Event: m.Event, HasAnswer: len(m.Answer) > 0 && string(m.Answer) != "null"}
		a.Numwant = int(number(m.Numwant, 0))
		a.Left = number(m.Left, -1)
		for i, o := range m.Offers {
			oid, err := binstr.DecodeID(o.OfferID)
			if err != nil {
				return nil, fmt.Errorf("offer %d: invalid offer_id: %w", i, err)
			}
			if o.Offer.Type != "offer" || o.Offer.SDP == "" {
				return nil, fmt.Errorf("offer %d: not an SDP offer", i)
			}
			a.Offers = append(a.Offers, Offer{ID: oid, SDP: o.Offer.SDP})
		}
		return a, nil
	case "scrape":
		sc := &Scrape{}
		var one string
		var many []string
		switch {
		case len(m.InfoHash) == 0 || string(m.InfoHash) == "null":
		case json.Unmarshal(m.InfoHash, &one) == nil:
			many = []string{one}
		case json.Unmarshal(m.InfoHash, &many) == nil:
		default:
			return nil, errors.New("invalid info_hash")
		}
		for _, s := range many {
			ih, err := binstr.DecodeID(s)
			if err != nil {
				return nil, fmt.Errorf("invalid info_hash: %w", err)
			}
			sc.InfoHashes = append(sc.InfoHashes, ih)
		}
		return sc, nil
	default:
		return nil, fmt.Errorf("invalid action in WS request: %q", m.Action)
	}
}

// number reads a JSON number or numeric string; anything else is def.
func number(raw json.RawMessage, def float64) float64 {
	if len(raw) == 0 || string(raw) == "null" { // JS Infinity is sent as null
		return def
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			return v
		}
	}
	return def
}

// AnnounceReply is the reply to an announce.
func AnnounceReply(infoHash [20]byte, interval, complete, incomplete int) []byte {
	b, _ := json.Marshal(map[string]any{
		"action":     "announce",
		"info_hash":  binstr.EncodeID(infoHash),
		"interval":   interval,
		"complete":   complete,
		"incomplete": incomplete,
	})
	return b
}

// AnswerMessage answers one offer on behalf of a remote peer.
func AnswerMessage(infoHash, remotePeerID, offerID [20]byte, sdp string) []byte {
	b, _ := json.Marshal(map[string]any{
		"action":    "announce",
		"info_hash": binstr.EncodeID(infoHash),
		"peer_id":   binstr.EncodeID(remotePeerID),
		"offer_id":  binstr.EncodeID(offerID),
		"answer":    map[string]string{"type": "answer", "sdp": sdp},
	})
	return b
}

// ScrapeCounts are the numbers in a scrape reply.
type ScrapeCounts struct {
	Complete   int `json:"complete"`
	Incomplete int `json:"incomplete"`
	Downloaded int `json:"downloaded"`
}

// ScrapeReply answers a scrape.
func ScrapeReply(files map[[20]byte]ScrapeCounts) []byte {
	f := make(map[string]ScrapeCounts, len(files))
	for ih, c := range files {
		f[binstr.EncodeID(ih)] = c
	}
	b, _ := json.Marshal(map[string]any{"action": "scrape", "files": f})
	return b
}

// Failure is an error reply (bittorrent-tracker's 'failure reason').
func Failure(action, reason string) []byte {
	b, _ := json.Marshal(map[string]any{"action": action, "failure reason": reason})
	return b
}
