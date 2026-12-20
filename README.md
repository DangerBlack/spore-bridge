# spore-bridge

A small local program that lets WebTorrent in the browser, and in particular
the [Spore](https://github.com/DangerBlack/spore) gate, download torrents
from classic BitTorrent peers (qBittorrent, Transmission, …) that only speak
TCP and only announce to UDP/HTTP trackers and the DHT.

Spore does not change. You run the bridge, then add one parameter to the magnet.

```
 browser (WebTorrent) ──WebRTC──► spore-bridge (127.0.0.1) ──TCP──► classic peers
```

## Install

Download the archive for your system from the
[releases](https://github.com/DangerBlack/spore-bridge/releases) (Linux,
macOS and Windows, amd64 and arm64; one static binary each), check it against
`SHA256SUMS`, and unpack it. Or build it (Go ≥ 1.26):

```sh
go build ./cmd/spore-bridge        # one static binary (CGO_ENABLED=0 works)
```

`spore-bridge version` prints the version.

Which archive: `amd64` for Intel and AMD processors, `arm64` for Apple
Silicon Macs (M1 and later), Windows on ARM and ARM Linux boards.

### First launch on macOS and Windows

The binaries are not code-signed, so macOS and Windows warn the first time.
The checksum in `SHA256SUMS` is how you know the file is the one the release
built.

**macOS** refuses to open it ("cannot be opened because the developer cannot
be verified", or "Apple could not verify…"). Remove the quarantine flag the
browser put on the download, once:

```sh
tar -xzf spore-bridge_*_darwin_arm64.tar.gz
cd spore-bridge_*_darwin_arm64
xattr -d com.apple.quarantine ./spore-bridge
./spore-bridge start
```

Or, after the first refusal, open *System Settings* → *Privacy & Security*
and click *Open Anyway* next to the message about `spore-bridge`.

**Windows** may show "Windows protected your PC" (SmartScreen). Click *More
info* → *Run anyway*. Run it from a terminal (PowerShell or Command Prompt)
in the unzipped folder, because it is a command-line program:

```powershell
.\spore-bridge.exe start
```

Windows may also ask whether to allow `spore-bridge` on networks. That is
for its WebRTC side, which listens on the network interfaces so Firefox can
reach it but accepts only this machine's own addresses (see
[Privacy](#privacy)); the tracker itself listens only on `127.0.0.1`. Allowing
*private networks* is enough. Not tested on Windows yet: if you clicked
*Cancel* and the browser never opens a pipe, allow it in *Windows Security* →
*Firewall & network protection* → *Allow an app through firewall*.

**Linux:** nothing to approve. `tar -xzf` keeps the executable bit.

## Use

```sh
./spore-bridge start
```

It prints:

```
  From an https:// gate (e.g. dangerblack.github.io), append:  &tr=wss://localhost:8000
    First time in each browser: open https://localhost:8000 and accept the certificate warning.
    Certificate SHA-256: 3F:A1:…
  From an http:// gate (e.g. http://localhost:8080), append:   &tr=ws://localhost:8000
```

**First time only, in each browser:** open `https://localhost:8000` and
accept the warning. The bridge uses a self-signed certificate made on its
first run, so nobody vouches for it and the browser asks:

- Firefox: *Advanced* → *Accept the Risk and Continue* (remembered).
- Chrome: *Advanced* → *Proceed to localhost (unsafe)* (remembered for a
  while, then it asks again).

The page then says the bridge is reachable. You can compare the fingerprint
with the one the bridge printed. The exception covers only this certificate on
`localhost:8000`.

Then open the magnet in the gate with the parameter appended:

```
https://dangerblack.github.io/spore/#magnet:?xt=urn:btih:…&dn=…&tr=wss://localhost:8000
```

Chrome also asks once whether the site may access devices on your local
network: allow it.

Why `wss://`: WebTorrent refuses `ws://` trackers on `https://` pages, so the
public gate can only reach the bridge over TLS. The same port serves both;
`ws://` is for gates served over `http://`.

Stop with Ctrl-C. The only file kept between runs is the certificate (see
below).

While it runs, `./spore-bridge status` (or `http://localhost:8000/status`)
shows each torrent, the peers found and the open pipes with their traffic.

### Flags

| flag | meaning |
|---|---|
| `-config file` | configuration file (default `spore-bridge.config.json`; if that default is missing, built-in defaults are used) |
| `-port n` | override `listen.port` |
| `-log-level l` | `debug`, `info`, `warn`, `error` |
| `-peer IP:port` | extra static peer, repeatable |
| `-no-dht`, `-no-trackers` | turn a peer source off |
| `-no-tls` | serve `ws://` only (https:// gates then cannot connect) |

### Configuration

Copy `spore-bridge.config.example.json` to `spore-bridge.config.json` and edit
it. Every field is optional.

| field | default | meaning |
|---|---|---|
| `listen.host` | `127.0.0.1` | must be loopback (`127.0.0.1`, `::1`, `localhost`); anything else is refused |
| `listen.port` | `8000` | WebSocket tracker port |
| `trackers` | 5 public UDP trackers | asked for peers for every infohash the browser requests |
| `dht` | `true` | look peers up in the DHT (never announces) |
| `staticPeers` | `[]` | `IP:port` addresses always tried |
| `announcePort` | `6881` | port sent to trackers. The bridge does not listen on it: it only opens outgoing connections |
| `maxPipesPerTorrent` | `20` | open pipes per torrent and browser tab |
| `maxPipesTotal` | `60` | open pipes in total (pending handshakes count too) |
| `connectTimeoutMs` | `5000` | TCP connect plus BitTorrent handshake |
| `uploadLimitKBps`, `downloadLimitKBps` | `null` | limits on the sum of all pipes, in KiB/s |
| `logLevel` | `info` | `debug` logs every message and every peer tried |
| `tls` | `true` | also serve `wss://` on the same port |
| `certFile`, `keyFile` | `""` | your own certificate pair (e.g. made with `mkcert`, which avoids the warning); empty = self-signed, generated once |
| `encryption` | `prefer` | `prefer`: plaintext, then MSE/PE if the peer refuses it; `require`: MSE/PE only; `disable`: plaintext only |

## How it works

1. The browser announces to `ws://localhost:8000` like it would to any
   WebSocket tracker, with a few WebRTC offers.
2. The bridge looks the infohash up in its trackers, the DHT and
   `staticPeers`.
3. For each remote peer it opens TCP and sends the BitTorrent handshake **on
   the browser's behalf** (the browser's `peer_id` and the reserved bytes
   WebTorrent uses). Dead peers and peers serving another infohash stop here.
4. Only when the remote has answered does the bridge answer one of the
   browser's offers, under the remote's `peer_id`.
5. When the data channel opens, the bridge gives the browser the remote's
   handshake, swallows the browser's own (already sent), and from then on it
   copies bytes both ways. It does not choose pieces, verify data or store
   anything.

If either side closes, the other is closed too.

## Privacy

The bridge provides **no anonymity**. It reveals your IP address to the
configured trackers, to DHT nodes and to every remote peer it connects to,
like any BitTorrent client. The trackers also learn which infohashes you
open.

Everything the browser sees stays on your machine. The WebSocket tracker
listens on loopback only. WebRTC also binds on your network interfaces,
because Firefox will not use loopback, but it accepts traffic only from this
machine's own addresses, and the answer sent to the page names it only as a
random `.local` name, so pages do not learn your LAN IP. Any web page you visit while the bridge runs
can use it, the same way it could use a public tracker. The `/status` page
refuses requests whose `Host` is not a loopback name, so other sites cannot
read it.

## The certificate

On its first run the bridge creates a self-signed certificate for
`localhost`, `127.0.0.1` and `::1` and keeps it in `~/.config/spore-bridge/`
(`cert.pem`, and `key.pem` readable only by you). It is valid for 5 years and
reused on every run, so the exception you grant the browser keeps working.
Delete the directory to get a new one (and accept it again). It is never
sent anywhere and covers nothing but your own machine.

To skip the warning entirely, make a certificate trusted by your browsers
with [mkcert](https://github.com/FiloSottile/mkcert)
(`mkcert localhost 127.0.0.1 ::1`) and set `certFile` and `keyFile`.

## Browsers

Tested with Chrome 159 and Firefox 162, from `https://` and `http://` pages,
with default browser settings.

- **Chrome:** accept the certificate once (it forgets it after a while), and
  allow local network access when the gate asks.
- **Firefox:** accept the certificate once. Firefox ignores loopback addresses
  in WebRTC, so the bridge also offers this machine's own network addresses
  (see Privacy).
- **Safari:** not tested.

If nothing happens, check the bridge's log: `browser connected` means the
page reached it. No such line means the browser refused before connecting
(certificate not accepted, local network access denied, or `ws://` used from
an `https://` page).

## Limits

- Peers reachable only over uTP are not used (planned, behind a `utp` build
  tag, because it needs cgo).
- The bridge never accepts incoming connections from the swarm, so it reaches
  only peers that accept connections.
- PEX messages pass through to the browser, which cannot use them (they are
  TCP addresses).

## Development

```sh
go test ./...                         # unit tests and bridge tests (loopback only)
go test -tags e2e ./e2e/...           # headless Chrome + TCP-only seeder, needs google-chrome
go test -tags e2e,firefox ./e2e/...   # the same in headless Firefox
```

Against the real gate (needs a checkout of Spore next to this one):

```sh
(cd ../spore && node tools/serve.mjs 8093) &
SPORE_GATE_URL=http://localhost:8093/ go test -tags e2e,gate -run Gate -v ./e2e/
```

That test seeds a small site from a TCP-only client, opens the gate with
`&tr=ws://localhost:<port>`, and passes once the whole site has come through
the bridge. It saves a screenshot of the rendered page.

`e2e/testdata/webtorrent.min.js` is copied from Spore's `vendor/`
(WebTorrent 3.0.21, MIT, see `webtorrent.LICENSE`).

## Releases

Pushing a semver tag builds and publishes a release
(`.github/workflows/release.yml`):

```sh
git tag v0.1.0 && git push origin v0.1.0     # v1.2.0-rc.1 makes a pre-release
```

The workflow refuses tags that are not `vMAJOR.MINOR.PATCH[-pre][+build]`,
runs the unit tests, builds every platform with `CGO_ENABLED=0` and the version
stamped in, and attaches the archives and `SHA256SUMS`.

## License

MIT, see [LICENSE](LICENSE). `e2e/testdata/webtorrent.min.js` is WebTorrent's,
also MIT ([webtorrent.LICENSE](e2e/testdata/webtorrent.LICENSE)).
