// Package rtc answers WebTorrent's non-trickle offers with pion and hands back
// the detached data channel.
package rtc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

// NewAPI returns a pion API for the bridge's side of each WebRTC connection.
//
// Candidates: loopback plus this machine's interface addresses. Firefox
// ignores loopback candidates (media.peerconnection.ice.loopback is false by
// default), so a loopback-only answer never connects there.
//
// The interface addresses are not written in the answer: with mDNS gathering
// every host candidate is advertised under one random "<uuid>.local" name,
// as browsers do, so the page does not learn the machine's LAN IP.
//
// Only ICE traffic from this machine's own addresses is accepted: the UDP
// ports are bound on the LAN interfaces, but nobody else gets past ICE (and
// DTLS would still need the browser's fingerprint).
func NewAPI() *webrtc.API {
	var se webrtc.SettingEngine
	se.DetachDataChannels()
	se.SetIncludeLoopbackCandidate(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeQueryAndGather)
	se.SetRemoteIPFilter(func(ip net.IP) bool { return IsLocalIP(ip) })
	return webrtc.NewAPI(webrtc.WithSettingEngine(se))
}

// IsLocalIP reports whether ip is loopback or assigned to one of this
// machine's interfaces. Interfaces are read on each call: addresses change
// (Wi-Fi, VPN) while the bridge runs.
func IsLocalIP(ip net.IP) bool {
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// Peer is one answered offer: a PeerConnection waiting for the browser's data
// channel.
type Peer struct {
	PC     *webrtc.PeerConnection
	Answer string
	dc     chan io.ReadWriteCloser
}

// Answer applies the offer, creates the answer and waits until ICE gathering
// is complete, so the returned SDP carries every candidate (WebTorrent does
// not trickle). The caller must Close the PeerConnection on every path.
func Answer(ctx context.Context, api *webrtc.API, offerSDP string) (*Peer, error) {
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, fmt.Errorf("new PeerConnection: %w", err)
	}
	p := &Peer{PC: pc, dc: make(chan io.ReadWriteCloser, 1)}
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnOpen(func() {
			raw, err := dc.Detach()
			if err != nil {
				dc.Close()
				return
			}
			select {
			case p.dc <- raw:
			default: // a second channel: WebTorrent opens one, refuse extras
				raw.Close()
			}
		})
	})
	fail := func(err error) (*Peer, error) {
		pc.Close()
		return nil, err
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offerSDP}); err != nil {
		return fail(fmt.Errorf("browser offer rejected: %w", err))
	}
	ans, err := pc.CreateAnswer(nil)
	if err != nil {
		return fail(fmt.Errorf("create answer: %w", err))
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(ans); err != nil {
		return fail(fmt.Errorf("set local description: %w", err))
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return fail(ctx.Err())
	}
	p.Answer = pc.LocalDescription().SDP
	return p, nil
}

// ErrNoDataChannel means the browser never opened the data channel.
var ErrNoDataChannel = errors.New("browser did not open the data channel (offer abandoned?)")

// WaitDataChannel waits for the browser's data channel to open.
func (p *Peer) WaitDataChannel(ctx context.Context) (io.ReadWriteCloser, error) {
	failed := make(chan struct{})
	var once sync.Once // pion runs state callbacks in separate goroutines
	p.PC.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateFailed || s == webrtc.PeerConnectionStateClosed {
			once.Do(func() { close(failed) })
		}
	})
	select {
	case dc := <-p.dc:
		return &channel{ReadWriteCloser: dc, pc: p.PC}, nil
	case <-failed:
		return nil, fmt.Errorf("%w: connection failed", ErrNoDataChannel)
	case <-ctx.Done():
		return nil, ErrNoDataChannel
	}
}

// channel closes the whole PeerConnection with the data channel: closing a
// detached data channel alone only starts an SCTP stream reset, and a pending
// Read stays blocked until the browser acknowledges it, which it never does
// once the page is gone.
type channel struct {
	io.ReadWriteCloser
	pc *webrtc.PeerConnection
}

func (c *channel) Close() error {
	err := c.ReadWriteCloser.Close()
	if perr := c.pc.Close(); err == nil {
		err = perr
	}
	return err
}
