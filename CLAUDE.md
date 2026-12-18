# spore-bridge — a local bridge between the browser (WebRTC) and the classic BitTorrent swarm (TCP)

## What it is

A **personal, local** program written in **Go**, switched on and off at will. It
lets a WebTorrent client in the browser (in particular the
[Spore](https://github.com/DangerBlack/spore) gate) download torrents that only
have UDP/HTTP trackers and classic peers (qBittorrent, Transmission, …).

**Spore is not modified.** The user appends `&tr=wss://localhost:8000` (from
the public `https://` gate) or `&tr=ws://localhost:8000` (from an `http://`
gate) to the magnet, and the browser announces to the bridge as it would to any WebSocket
tracker.

## Goals

- One static binary: `spore-bridge start`, stopped with Ctrl-C. No daemons, no
  system services. The only state on disk is the self-signed certificate (see
  "wss:// and the certificate"), kept so the browser exception survives.
- Everything local: the WebSocket tracker listens only on loopback. WebRTC
  binds on loopback and on the machine's interfaces (Firefox ignores loopback
  candidates), advertises them only as an mDNS `.local` name, and accepts ICE
  only from this machine's own addresses (see "Firefox and loopback").
- The browser talks **directly** to the remote peers. The bridge carries bytes:
  it does not pick pieces, verify hashes or store data.
- Predictable and observable behaviour: a readable log says which infohashes
  were requested, which peers were found and which pipes are open.

## Out of scope (for now)

- A public or shared bridge: no publicly trusted certificate, no tunnels
  (bore, ngrok, cloudflared: they would expose an unauthenticated bridge to
  anyone with the URL), no listening on any interface other than loopback for
  the tracker, no authentication.
- Seeding, caching, or downloading pieces on the browser's behalf.
- Accepting incoming TCP connections from the swarm. The bridge only opens
  outgoing connections.
- A GUI or tray icon. Maybe later.

## How it works

```
 browser (WebTorrent)            spore-bridge                         classic swarm
 ────────────────────            ────────────                         ─────────────
 announce + N offers ──ws──►  local WS tracker
                              │ looks up peers for the infohash:
                              │   configured UDP/HTTP trackers + DHT ──► list of IP:port
                              │ for each candidate remote peer:
                              │   1. opens TCP, does the BT handshake ◄═══►  remote peer
                              │   2. only if it answers: creates a
                              │      WebRTC peer and answers one offer
 ◄── answer (remote peer_id) ─┤
 data channel ◄════════════►  │   3. byte pipe data channel ⇄ TCP
```

The key fact is that **the BitTorrent wire protocol is identical over WebRTC and
over TCP**: same handshake, same messages, same BEP 10 extensions
(`ut_metadata`, `ut_pex`). After the handshake the bridge is a pipe.

### The WebSocket tracker protocol

It is defined in practice by the JS code of
[`bittorrent-tracker`](https://github.com/webtorrent/bittorrent-tracker)
(`lib/server/parse-websocket.js`, `lib/client/websocket-tracker.js`). In Go it
is rewritten by hand: when in doubt, the JS code is the specification.

Messages are JSON. `info_hash`, `peer_id` and `offer_id` are 20-byte "binary"
strings (see below).

- Browser → tracker:
  `{action:'announce', info_hash, peer_id, uploaded, downloaded, left, event, numwant, offers:[{offer:{type:'offer', sdp}, offer_id}]}`
- Tracker → browser (reply to the announce):
  `{action:'announce', info_hash, interval, complete, incomplete}`
- Tracker → browser (reply to one offer, one per peer):
  `{action:'announce', info_hash, peer_id, offer_id, answer:{type:'answer', sdp}}`
- There is also `action:'scrape'`: it must be answered, even if only with
  estimated counts.

WebTorrent's offers are **non-trickle**: the SDP already contains every ICE
candidate. The bridge's answer must be complete too: `CreateAnswer`,
`SetLocalDescription`, wait on `webrtc.GatheringCompletePromise(pc)`, then
`pc.LocalDescription()`. The browser creates the data channel (it is the
offerer); the bridge receives it through `pc.OnDataChannel`.

The browser sends at most 5 offers per announce (`Math.min(numwant, 5)` in
`websocket-tracker.js`) and renews them every `interval`. Each unused offer
expires after 50 s (`OFFER_TIMEOUT`): the bridge drops offers after 40 s and
answers only as many as it has handshaken peers for. To get fresh offers when
it has peers waiting, the bridge replies with a short `interval` (10 s), and
60 s otherwise.

### wss:// and the certificate

WebTorrent's tracker client **skips every `ws://` tracker on an `https://`
page** (`bittorrent-tracker/lib/client.js`, "Skip ws:// trackers on https://
sites"): the public gate can never reach `ws://localhost`, in any browser.
So the bridge serves `wss://` too, on the **same port**: `internal/localtls`
classifies each connection by its first byte (0x16 = TLS handshake) and wraps
it in TLS or not. `ws://` keeps working for `http://` gates and for `status`.

- With no `certFile`/`keyFile`, a self-signed certificate for `localhost`,
  `127.0.0.1` and `::1` is generated once in `~/.config/spore-bridge/`
  (`os.UserConfigDir`), valid 5 years, key mode 0600, and reused: the browser
  exception the user grants is per certificate. Regenerated if missing,
  unreadable, expiring within a day or not covering localhost. A
  user-supplied pair (e.g. from mkcert) is loaded, never replaced.
- It must be a **non-CA server certificate** (`IsCA: false`, serverAuth):
  Firefox refuses a CA certificate used as a server's with an error that
  cannot be clicked past (`MOZILLA_PKIX_ERROR_CA_CERT_USED_AS_END_ENTITY`).
  For the same reason Go's `httptest.NewTLSServer` certificate cannot be
  used for Firefox tests.
- The user accepts it once per browser by opening `https://localhost:8000`
  (a landing page then confirms it). Firefox keeps the exception; Chrome
  forgets it after a while.
- `TestHTTPSPageSkipsWS` asserts WebTorrent's "Unsupported tracker protocol"
  warning: if WebTorrent ever drops that rule, the test says so.

### Firefox and loopback

Firefox ships `media.peerconnection.ice.loopback = false`: it ignores
loopback ICE candidates, so a loopback-only answer never connects
(`TestFirefoxDownload` failed that way). `rtc.NewAPI` therefore gathers on all
interfaces, with pion's mDNS mode `QueryAndGather`: every host candidate is
advertised as one random `<uuid>.local` name, so the page never learns the LAN
IP (checked in `TestAnswerOnlyAfterGoodHandshake`). `SetRemoteIPFilter`
accepts ICE only from loopback and the machine's own interface addresses
(re-read on each check: Wi-Fi and VPN addresses change). Chrome and Firefox
both resolve the `.local` name.

### "Binary" strings in the JSON (the most likely bug)

In JS each of the 20 bytes becomes a character with code 0–255, and
`JSON.stringify` encodes it as UTF-8. In Go you must **not** use `string(b)`,
which corrupts bytes above 127. A dedicated package (`internal/binstr`) is
needed:

- `Encode([]byte) string`: each byte becomes the rune with the same value
  (effectively latin1 → UTF-8).
- `Decode(string) ([]byte, error)`: each rune must be < 256, otherwise it is an
  error. The length must be 20 for `info_hash`, `peer_id` and `offer_id`.

Test it with all 256 byte values and with a real message captured from
WebTorrent.

### TCP handshake first, then the answer (design decision)

WebTorrent learns a peer's `peer_id` from the tracker, before the handshake. To
avoid mismatches, and to never answer with dead peers:

1. From the announce, the bridge knows the browser's `info_hash` and `peer_id`.
2. It opens TCP to the remote peer and sends the BT handshake **on the
   browser's behalf**: `19 "BitTorrent protocol"`, the reserved bytes,
   `info_hash`, the browser's `peer_id`. For the reserved bytes use the ones
   WebTorrent sends, kept in `bt.WebTorrentReserved`:
   `00 00 00 00 00 10 00 04` (BEP 10 extensions + BEP 6 fast; the DHT bit is
   off in the browser). Taken from `bittorrent-protocol`'s `handshake()` and
   `webtorrent/lib/peer.js`; the e2e tests download with it.
3. It reads the remote's handshake, checks that the infohash matches and takes
   its `peer_id`.
4. Only now does it answer an offer, using the remote's `peer_id`.
5. When the browser sends its own handshake on the data channel, the bridge
   **swallows it** (it has already been sent) and gives the browser the
   remote's handshake it already received. From then on: a transparent pipe in
   both directions.

**Verified in milestone 1:** WebTorrent accepts this scheme. In
`webtorrent/lib/peer.js` `onHandshake` checks only that the infohash matches
and that the peer_id is not its own; the tracker's peer_id is used only to
deduplicate peers (`peer.id`). The e2e tests and the real gate download
through it.

### Where remote peers come from

The browser's announce carries only the infohash, not the original magnet's
trackers. So:

- `trackers` in the config file: a list of public UDP/HTTP trackers to ask for
  peers for every infohash.
- DHT, on by default: finds peers without announcing.
- `staticPeers` in the config file: IP:port addresses that are always tried,
  for tests and debugging.
- Announcing to UDP trackers requires a port: use the configured one, even
  though the bridge does not listen on it, and send `event: stopped` on
  shutdown.
- PEX messages passing through the pipe: the browser sees them but cannot use
  them (they are TCP addresses). That's fine, don't intercept them. Optional,
  later: read them from the pipe to discover more peers.

## Stack

- Go ≥ 1.26.12 (required by `anacrolix/torrent` v1.66; the `go` command
  fetches the toolchain by itself), a single module, `CGO_ENABLED=0` for the
  default build.
- `github.com/pion/webrtc/v4` for the WebRTC side.
  - `SettingEngine.DetachDataChannels()` and `dc.Detach()` give an
    `io.ReadWriteCloser`, so a pipe is one `io.Copy` per direction, with
    backpressure handled naturally. The read buffer must be at least as large
    as the largest message WebTorrent sends: 256 KiB (`pipe.MessageBuf`),
    because Chrome's offers advertise `a=max-message-size:262144`.
  - ICE on loopback only: an interface/IP filter on the `SettingEngine`, with
    loopback candidates enabled (check the exact option name in the pion
    version used).
  - `SetICEMulticastDNSMode` in query mode, to resolve Chrome's `.local`
    candidates.
- `github.com/coder/websocket` for the WebSocket server (or
  `gorilla/websocket`).
- `github.com/anacrolix/dht/v2` for the DHT.
- The tracker package of `github.com/anacrolix/torrent` for outgoing UDP/HTTP
  announces (check the current API).
- `github.com/anacrolix/torrent/mse` for MSE/PE encryption (milestone 2).
- `github.com/anacrolix/go-libutp` for uTP (milestone 3). It uses cgo, so it
  goes behind the `utp` build tag: the default binary stays static.
- Also used, each for a reason:
  - `github.com/pion/ice/v4`: only for the `ice.MulticastDNSModeQueryOnly`
    constant (part of pion, already a dependency of webrtc).
  - `github.com/anacrolix/log`: only to quiet the DHT, whose config takes that
    logger type (already a dependency of the DHT).
  - `github.com/chromedp/chromedp`: e2e tests only (listed under Tests).
- Standard library: `log/slog` for logging, `flag` for the command line,
  `signal.NotifyContext` for shutdown, plus `golang.org/x/time/rate` for
  bandwidth limits.

## Layout

```
cmd/spore-bridge/   main: flags, config, startup, clean shutdown
internal/config/    reading and validating spore-bridge.config.json
internal/binstr/    binary strings in the JSON (see above)
internal/wstracker/ WS server: announce/scrape parsing, replies, pending offers
internal/peers/     peer lookup: UDP/HTTP trackers, DHT, staticPeers, dedup
internal/bt/        BitTorrent handshake (write, read, checks)
internal/rtc/       pion: non-trickle answer, data channel detach, ICE filters
internal/localtls/  self-signed certificate, ws:// + wss:// on one port
internal/pipe/      data channel ⇄ TCP pipe, bandwidth limits, teardown
internal/bridge/    orchestration per (browser socket, infohash): lookup,
                    handshake, offer bookkeeping, answer, pipes, status
internal/testutil/  test helpers (udptracker: a BEP 15 fake tracker)
e2e/                end-to-end tests (e2e build tag; gate_test.go also
                    needs the gate tag and a running Spore gate;
                    firefox_test.go the firefox tag and Firefox installed)
```

## Configuration

A `spore-bridge.config.json` file (path set with `-config`), plus command-line
overrides:

```json
{
  "listen": { "host": "127.0.0.1", "port": 8000 },
  "trackers": ["udp://tracker.opentrackr.org:1337/announce"],
  "dht": true,
  "staticPeers": [],
  "announcePort": 6881,
  "maxPipesPerTorrent": 20,
  "maxPipesTotal": 60,
  "connectTimeoutMs": 5000,
  "uploadLimitKBps": null,
  "downloadLimitKBps": null,
  "logLevel": "info",
  "encryption": "prefer",
  "tls": true,
  "certFile": "",
  "keyFile": ""
}
```

- `tls`: serve `wss://` on the same port (default true; `-no-tls` to turn
  off). `certFile`/`keyFile`: both or neither; empty = generated certificate.
- `encryption`: `prefer` (plaintext, then MSE/PE if the peer drops the
  plaintext handshake or answers with something else), `require`, `disable`.

- `listen.host` accepts loopback only: anything else makes the program refuse
  to start, with a clear message.
- Bandwidth limits apply to the sum of all pipes.
- With no config file, the defaults apply.

## Intended use

```sh
go build ./cmd/spore-bridge              # default static build
go build -tags utp ./cmd/spore-bridge    # with uTP (needs cgo)
./spore-bridge start
```

Then, in the Spore gate, append `&tr=wss://localhost:8000` to the magnet
(`ws://` only works from `http://` gates: WebTorrent skips `ws://` trackers
on `https://` pages). Once per browser, open `https://localhost:8000` and
accept the self-signed certificate. Chrome also asks once per site for local
network access. Safari is not tested: document what happens there, without
working around it.

On startup the bridge prints the exact parameter to append to the magnet.

## Known pitfalls

- **Binary strings:** see the dedicated section. Every 20-byte field goes
  through `internal/binstr`, never through a direct conversion.
- **mDNS:** browsers hide local IPs in ICE candidates behind `xxxx.local`
  names, and so does the bridge (see "Firefox and loopback"). If multicast is
  blocked on the machine, neither side resolves the other's name; incoming
  checks still create peer-reflexive candidates.
- **MSE/PE encryption:** peers set to "require encryption" reject a plaintext
  handshake. Milestone 2: handle MSE on the TCP side with
  `anacrolix/torrent/mse` and pass plaintext to the browser. The pipe stays
  stateless, but is no longer transparent.
- **uTP:** peers reachable only over uTP are excluded until milestone 3, and
  even then only in the build with the `utp` tag.
- **Teardown:** closing a *detached* pion data channel only starts an SCTP
  stream reset: a pending `Read` stays blocked until the browser acknowledges
  it, which never happens if the page is gone. Closing a data channel must
  close its whole `PeerConnection` (`rtc.channel.Close`).
- **Hijacked WebSockets:** `http.Server.Shutdown`/`Close` do not touch them;
  `wstracker.Server.Close` ends them, then `Wait`.
- **Session start:** a session's goroutine may run before its first announce
  is recorded: its idle clock starts at creation.
- **Teardown:** if the TCP connection drops, the data channel is closed, and
  vice versa, always. Each pipe has one `context` and a single idempotent close
  function. No pipe may stay half-open, and no goroutine may outlive its pipe.
- **Duplicate peers:** the same IP:port must not end up in two pipes for the
  same infohash.
- **Expired offers:** answering an offer the browser has already abandoned
  never yields a data channel. Keep a timeout and release the
  `PeerConnection`.

## Milestones

Status (2026-12-18): 1, 2 and 4 are done, plus `wss://` with a self-signed
certificate and Firefox support; 3 (uTP) is not started.

1. **Plaintext prototype, TCP only.** WS server, peer lookup (staticPeers,
   trackers, DHT), early handshake, pipe. Goal: Spore opens a test torrent
   seeded by a TCP-only client and downloads a file.
2. **MSE/PE** on the TCP side.
3. **uTP**, behind the `utp` build tag.
4. **Polish:** bandwidth limits, a `spore-bridge status` command (or a
   `GET /status` endpoint on loopback) showing active pipes and traffic per
   infohash.

## Tests

Every test must fail when the part it checks is removed.

- `go test ./...` for unit tests: `binstr` (all 256 bytes, wrong lengths,
  runes ≥ 256), `wstracker` parsing and replies on real messages captured from
  WebTorrent, `bt` handshake (different infohash, truncated handshake).
- `go test -tags e2e ./e2e/...` for end-to-end tests, all local, no network:
  - a TCP-only seeder on `127.0.0.1`, built with `anacrolix/torrent` with
    WebRTC disabled, seeding a file generated by the test;
  - the bridge, with the seeder in `staticPeers`;
  - headless Chrome driven by `chromedp`, opening a test page with
    `webtorrent.min.js` (copied from Spore's `vendor/`, MIT licence) and
    downloading the file with `tr=ws://127.0.0.1:<port>`. The downloaded file
    must have the same hash as the original.
  - A second test with a fake UDP tracker (BEP 15, a few dozen lines inside
    the test) instead of `staticPeers`.
- **Dead peer:** an IP:port that does not answer never produces an answer.
- **Wrong infohash:** a remote answering with a different infohash is dropped
  before the answer.
- **Teardown:** killing the seeder closes the data channels. Closing the page
  closes the TCP connections. No extra goroutines remain after teardown (count
  with `runtime.NumGoroutine` or `goleak`).
- **Loopback required:** `listen.host: "0.0.0.0"` makes startup fail.
- **Against the real gate:** at least one documented manual test with Spore
  served by `node tools/serve.mjs` from the Spore repository.

## Rules for contributors

- Do not modify Spore. If something seems to require it, stop and write it here
  as an open question.
- `gofmt`, `go vet` and `staticcheck` clean before every commit.
- No dependencies beyond those listed here without a reason written here.
- The default build stays `CGO_ENABLED=0`.
- Readable errors: every refusal says what happened and what to do.
- Privacy, to be stated in the README: the bridge reveals the user's IP to the
  configured trackers and to remote peers, like any BitTorrent client. It
  provides no anonymity.

## CI and releases

- `.github/workflows/checks.yml`: gofmt, vet and staticcheck (all build
  tags), the static build, `go test -race ./...`, then the e2e tests in Chrome
  and Firefox on the runner.
- `.github/workflows/release.yml`: a pushed tag `vMAJOR.MINOR.PATCH`
  (optionally `-pre`, published as a pre-release, and `+build`) runs the unit
  tests and builds `CGO_ENABLED=0` binaries for linux, darwin and windows on
  amd64 and arm64, with `-X main.version=<tag>` (`spore-bridge version`), as
  archives with README, LICENSE and the example config, plus `SHA256SUMS`.
  Tags that are not semver fail the workflow and publish nothing.
- Never commit: the binary, `spore-bridge.config.json`, captures (`raw/`,
  `*.har`), certificates or keys. `.gitignore` covers them.

## Open questions

- ~~Does WebTorrent check the handshake's `peer_id` against the tracker's?~~
  No (see "TCP handshake first").
- Chrome's Local Network Access asks before the public gate may reach
  localhost (now over `wss://`): one prompt per site. Was: it blocks
  `ws://localhost` from the public gate
  (`https://dangerblack.github.io/spore/`) until the user allows the site.
  Spore shows nothing about it. Should Spore detect a failed `ws://localhost`
  tracker and tell the user? (A Spore change: not done here.)
- Real public swarms are only partly tested (all tests are local): check DHT and
  tracker lookups, MSE against qBittorrent set to "require encryption", and
  speed with many pipes.
- How many pipes per torrent give good speed without saturating pion's CPU
  (DTLS and SCTP per pipe)?
- Is it worth reading PEX from the pipe to find more peers, or are DHT and
  trackers enough?
