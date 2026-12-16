# Decision log

Why the system is the way it is. These are settled: read the reasoning before proposing a
reversal, and if one is ever reversed, update this file in the same change.

Numbering is stable — code comments reference these identifiers.

---

## D1 — Jellyfin is the frontend; our code is a backend

**Decision:** Do not build a player or a per-device UI. Use Jellyfin everywhere and feed it
`.strm` files.

**Why:** An Apple TV cannot run an arbitrary web app well, but it runs Jellyfin natively. One
backend plus Jellyfin's existing clients means never rebuilding a player per device.

**Rejected:** A custom web app as the primary watch interface. Fine in a browser, a dead end
for the living room.

## D2 — TorrServer, not a hand-rolled engine

**Decision:** Use TorrServer as the torrent-to-HTTP engine.

**Why:** General torrent libraries persist every piece and seed whole files — the direct cause
of a previous build filling its disk. TorrServer is built for streaming, with a bounded
RAM-backed ring buffer that evicts behind the playhead. Storage stays flat and there is little
to seed. It is also a single Go binary, which fits the no-Docker rule.

**Rejected:** Re-using WebTorrent with a custom store, LRU eviction, sequential pieces and
destroy-on-stop. Possible in principle; it is exactly the fiddly plumbing TorrServer already
solved.

## D3 — No debrid service

**Decision:** Torrent streaming, not a paid debrid provider with an rclone mount.

**Why:** Cost. Debrid is the cleaner answer for both privacy and instant start, and it is ruled
out on budget alone.

**Consequence:** Privacy leans on WireGuard plus a kill switch plus minimised seeding instead
of debrid's HTTPS-direct model.

## D4 — No Docker

**Decision:** Native binaries and single-binary deploys only.

**Why:** Operator preference, and every component supports it: TorrServer is one Go binary,
Jellyfin has an apt repository, Prowlarr ships a self-contained tarball, and the orchestrator
builds to one static binary.

## D5 — Go for the orchestrator

**Decision:** Go.

**Why:** The workload is I/O-bound orchestration glue — HTTP calls, JSON, file writes,
webhooks, a few background loops. Go gives a single static binary, a cheap long-running daemon,
trivial concurrency, static types, and fast compiles. TorrServer is also Go, which helps when
debugging the integration.

**Rejected:** Rust (borrow-checker and async friction for performance the network guarantees
you will never notice); Node (its ecosystem advantage evaporates once TorrServer is the
engine); Python (needs an interpreter and a venv on the box).

## D6 — Availability is owned here, not by Radarr/Sonarr/Jellyseerr

**Decision:** Availability means **resolvable** — a healthy magnet exists right now. The *arr
stack is kept out of the streaming library's availability path entirely.

**Why:** *arr defines available as "a downloaded file exists", which streaming never satisfies,
producing perpetual missing states and faked import events. Jellyseerr inherits this through
its *arr coupling.

**Allowed:** A two-library hybrid — an *arr-managed library of real files alongside the
streaming library. Never both models in one library.

## D7 — Minimise seeding

**Decision:** A bounded RAM cache, a low but nonzero upload cap, drop-after-validate, and
drop-on-playback-stop.

**Why:** Most seeding is idle post-watch seeding of a completed file, and dropping kills it. A
bounded cache means there is never a complete file to share in the first place. Upload is low
but **not zero**: true zero gets you choked under tit-for-tat and wrecks your own stream.

**Evolved:** The queue worker now drops each torrent the moment it has validated the file and
written the `.strm`; playback re-adds on demand. Requesting a whole season therefore leaves
*zero* background torrent load.

## D8 — Seeders dominate the picker's score

**Decision:** Swarm health is the primary factor. Codec, audio and container are tie-breakers
that can never outrank a meaningfully better-seeded release.

**Why:** A low-seed release in a "better" codec stalls or is simply dead, which is useless for
streaming. An earlier picker weighted preferred codec at +300 and capped seeders at +40, and
duly chose a dead 16-seeder release over a live one with over a thousand. Seeder count is also
a rough liveness signal, so high-seed picks survive validation and playback far more often.

## D9 — Resolve-at-Play

**Status: implemented.** `/play/movie/{tmdb}` and `/play/tv/{tmdb}/{season}/{episode}` exist,
and `.strm` files contain those URLs.

**Decision:** The `.strm` points at a stable, identity-keyed orchestrator URL rather than a
frozen `link=<hash>`. At play time the orchestrator serves a cached hash if it is still
connectable, and otherwise searches again, ranks by current seeders, validates, and streams.

**Why:** A baked hash decays. Seeders die, releases vanish, and the pointer rots — forcing a
bulk re-request cycle. Identity-keyed resolution makes the library self-healing, and collapses
validation into the same on-demand step as playback so it stops competing with streaming for
TorrServer's single cache.

**Trade-off:** 5–15 seconds on a cold first play, mitigated by the per-item hash cache, the
indexer-warmup task, and next-episode pre-warming.

**Would change my mind:** only if sub-second cold start mattered more than self-healing — in
which case, baked hashes plus aggressive periodic re-validation. Not recommended.

## D10 — The VPN server must support P2P; port forwarding is an optional bonus

**Decision:** Require a server the provider flags for P2P. Where the provider offers NAT-PMP
port forwarding, a keeper service holds the mapping and keeps TorrServer's listen port in sync.

**Why:** On a non-P2P or strict-NAT server, tracker announces and peer *connections* succeed
but **piece data will not transfer** — torrents connect to dozens of seeders and download zero
bytes. It looks exactly like a bug and is not one. Port forwarding, where available, roughly
doubled connectable seeders in testing.

**Diagnose** with a stream read reaching HTTP 206, **not** with TorrServer's `downloaded`
counter, which stays at 0 until something actually reads the file.

**Scope:** NAT-PMP is provider-specific (a `10.2.0.1` gateway on some providers) and entirely
optional. Without it, leeching still works; only inbound connectivity is reduced.

## D11 — Remux and audio transcode on; video transcode off

**Decision:** On the Jellyfin user policy, enable playback remuxing and audio transcoding,
disable video transcoding.

**Why:** Disabling *everything* produces "media is not supported by this client" for an
h264-in-MKV release in a browser — the cheap container remux and audio transcode that fix it
were forbidden along with the expensive one. The thing that actually saturates a network is
**video** transcoding: a full re-encode while pulling from the swarm. Remux and audio transcode
pull at playback rate. A truly video-incompatible release now fails instead of re-encoding, and
the picker's direct-play preference keeps that rare.

## D12 — Playback pre-empts background work

**Decision:** Active playback is realtime priority. Background workers and daemons must yield.

**Why:** A bulk re-request worker churning torrents through TorrServer's single shared cache and
BT client **crashed the BT engine mid-session** — every subsequent add returned 500 — and
degraded playback badly.

**Implemented:** `GET /api/playback/active` reports playback as active when the orchestrator
is proxying any stream or any Jellyfin session is playing. Counting streams catches a transcode
Jellyfin has no session for, which still reads a `/play` URL; sessions catch a paused player
that holds no connection. An open stream answers without asking Jellyfin; otherwise a Jellyfin
error reads as active. The watchdog skips its TorrServer probe entirely while a stream is live, and requires two
consecutive failures before restarting anything. The port-forward keeper defers its
restart-on-port-change until playback stops. Resolve-at-Play removed the background bulk
resolve phase that caused the original problem.

**Residual:** a session *paused* during a genuine crash reads as playing and briefly delays
recovery. Acceptable.

## D13 — No user-specific paths; FHS, config and environment everywhere

**Status: applied.** The system installs and runs entirely under FHS paths with dedicated
service users.

**Decision:** Nothing hardcodes a developer's machine — no `/home/<user>` paths, no baked-in
usernames. Use `/opt/jellyfreedom`, `/etc/jellyfreedom`, `/var/lib/jellyfreedom`,
`/opt/vpntorrent`; read the service user dynamically; make paths overridable by config or
environment.

**Why:** A released stack installs on arbitrary machines. Identical-to-mine paths break every
install but one.

## D14 — VPN configs are owned by the orchestrator, not `/etc/wireguard`

**Decision:** WireGuard configs are uploaded, listed, activated, deleted and downloaded from
the admin dashboard. They live in an orchestrator-owned directory
(`/var/lib/jellyfreedom/vpnconfigs`, mode 700) so the app can manage them **without root**.
Activation materialises the chosen config there and restarts the namespace units.

**Why:** Chosen over a privileged file-writing helper that could write anywhere under
`/etc/wireguard`. `wg-quick` is granted read access through an AppArmor local override.
Uploading never activates: that is always an explicit click.

**Consequence:** because the service user controls the bytes root's `wg-quick` will parse,
sanitisation is not optional — see D16.

## D15 — Provider-agnostic WireGuard; the release ships zero secrets

**Decision:** The system requires only a valid WireGuard config, from any provider or
self-hosted. Nothing is tied to one vendor. The release bundle ships no API keys and no VPN
configs.

**How it is enforced:**
- The tunnel, kill switch and namespace DNS are provider-neutral. DNS uses public resolvers
  *through the tunnel*, so there is no real-IP leak and no dependency on a provider's own
  resolver (overridable with `VPNTORRENT_DNS`). The endpoint is derived from the config file.
  Upload validation checks only WireGuard structure.
- NAT-PMP port forwarding is optional and degrades silently to nothing (D10).
- The sample config has empty keys and a placeholder `public_url`; the build script copies only
  that sample and never a live config, database or VPN config; `.gitignore` excludes all of
  them.

## D16 — One root-owned helper with a closed verb set, and two-layer config sanitisation

**Decision:** All privileged operations go through `/opt/vpntorrent/jf-netns-helper`, root-owned
in a root-owned directory, reachable through sudo rules that name exact verbs with **no
free-form arguments**: `status`, `exit-ip`, `leakcheck`, `routes`, `vpn-up`, `vpn-down`, plus
five fixed `systemctl restart` commands.

**Why:** The previous policy granted `ip netns exec vpntorrent /usr/bin/curl *` as root. That is
root-equivalence: `curl -o` writes any file as root, `curl file://` reads any file, and
`wg show <if> private-key` prints the tunnel's private key. Every dynamic value that used to
cross the sudo boundary — the `--resolve` address, the config path — is now computed inside the
helper, on the trusted side.

The same policy previously used `/bin/systemctl`, which sudo never matches: it compares the
resolved path (`/usr/bin/systemctl`) and does not follow the merged-`/usr` symlink. Every
service restart from the dashboard was silently denied.

**Sanitisation, in two layers.** `wg-quick` runs `PostUp`/`PostDown`/`PreUp`/`PreDown` through
`bash` as root, and the config directory is writable by the service user (D14) — one uploaded
`PostUp` line would be a root shell. So: the upload handler strips those directives plus
`Table`, `SaveConfig` and `DNS`; and at bring-up the helper **rebuilds** the config from scratch
into a root-owned file under `/run`, emitting only allow-listed keys and refusing any value
carrying shell metacharacters. Rebuilding rather than filtering removes any parser differential.
`Table` is dropped specifically because it can suppress route installation and silently defeat a
routing-based kill switch.

**Both layers are required:** layer two makes the escalation impossible rather than merely
unlikely, and survives any future bug in layer one.

## D17 — Capability URLs for playback; a shared secret for the webhook

**Decision:** `/play/...` and `/proxy/stream` stay unauthenticated but carry an HMAC over the
item's identity, computed with a server-side key generated on first run. The Jellyfin webhook is
authenticated with a shared secret and fails closed.

**Why:** Jellyfin fetches a `.strm` URL with no session cookie, so requiring a login would break
every client. But an open `/play` used to accept any identity, and `/proxy/stream` accepted any
attacker-supplied info hash and would add that torrent — an unauthenticated stranger could make
the box download arbitrary content over the owner's VPN. `/proxy/stream` kept that gap until
0.7.0, where it became an existence oracle over the library as well; it now carries a token over
`hash:<infohash>:<index>` in its own key space. Possession of a valid `.strm` is now
the credential. Enforcement switches on only after a startup pass has rewritten every existing
`.strm`, so it cannot break a pre-existing library.

The webhook is state-changing and cannot carry a session, so it uses the custom header the
Jellyfin plugin does support. With no secret configured it refuses every call rather than
accepting anonymous ones.

## D18 — The installer proves what it claims, and never destroys what it cannot rebuild

**Decision:** Four rules, each learned from a specific failure:

1. **Never report success for a component that has not been proved to work.** A file existing is
   not evidence. FlareSolverr is probed in three stages, and only a real HTTPS fetch counts —
   its own startup self-test reads the browser's version and navigates nowhere, so a browser
   that dies on its first real fetch passes the naive check and presents to the user as
   "searches return nothing".
2. **Never truncate; rename.** An earlier installer replaced FlareSolverr's bundled 462 MB
   Chrome with a 61-byte wrapper pointing at `/usr/bin/chromium-browser` — which on Ubuntu is a
   transitional package containing only a shim that execs the snap. `apt-get install
   chromium-browser` exits 0 while installing no browser, so the fallback never ran, there was
   no backup, and re-running reported "present — left alone". Unrecoverable without a 233 MB
   re-download.
3. **Never pin what upstream may retag.** The pinned TorrServer tag was removed upstream and
   began returning 404, so fresh installs got no streaming engine while the installer still
   printed "Installed". The current release is resolved at runtime, with a pin only as fallback.
4. **Never discard a third-party installer's output.** Jellyfin's upstream script deliberately
   reads `/dev/tty`, so piping it into `bash` *cannot* skip its confirmation prompt. With output
   redirected to `/dev/null` it hung forever, silently. It now runs with upstream's supported
   `SKIP_CONFIRM` and everything is teed to a log.

Corollary: re-running the installer is the supported repair path, so it must be idempotent and
must never touch user config, data or VPN configs. `--update` therefore runs the new bundle's
own installer rather than hand-swapping files — an update that only replaced the binary could
never deliver a new unit, a fixed sudoers path, or a new privileged helper.

## D19 — The bundled Chrome is fine; the sandbox is the problem

**Decision:** Run FlareSolverr's bundled browser as shipped. Do not substitute a system browser.

**Why:** The belief that bundled Chromium 142 crashes on newer kernels is **wrong** — verified
by strace. What actually happens without `--no-sandbox` is `FATAL … No usable sandbox!`, because
Ubuntu 24.04 and later restrict unprivileged user namespaces via AppArmor and FlareSolverr's
`chrome_sandbox` ships mode 0755 rather than setuid, leaving no fallback. Upstream already
passes `--no-sandbox` itself, so a wrapper adding it was always redundant and only obscured
which binary really ran.

**Consequence:** the browser runs with reduced isolation. Do not point FlareSolverr at untrusted
URLs.

**Also:** the bundle is a desktop build. A server image lacks about ten of the libraries it
links (X11 composite/damage/fixes, ALSA, ATK, AT-SPI, cairo, CUPS, pango, and
`libwayland-server` through `libgbm`), and without them it cannot even load — which on a stock
Ubuntu 24.04 server sent every install to the run-as-root fallback. The installer installs
them, choosing the `*t64` package names where they exist (Ubuntu 24.04) because the old names
are virtual there and `apt-get install` refuses them.

**Note:** FlareSolverr publishes x64 binaries only, so it is skipped on arm64 with an explicit
message rather than installing a binary that cannot exec. Running it from source against a
distribution `chromium` is the arm64 path — that is what the official multi-arch container does
internally, and it needs no Docker to replicate.

---

## D20 — Web sources are proxied, never redirected

**Decision:** When a pasted link plays, the orchestrator fetches the media and forwards the
bytes. It does not answer with a `302` to the CDN.

**Why:** Redirecting is free — no bandwidth crosses this box, and it is four lines of code.
It also defeats the entire point. The Apple TV would connect to the site directly, so the
site would see the viewer's home address, which is the one thing the namespace exists to
prevent. It breaks on the merits too: many sites refuse a CDN request whose `Referer` does
not match the one their player sends, and a redirected client sends its own.

**Consequence:** every byte crosses the machine twice, and the orchestrator holds an open
upstream connection for the length of a video. Accepted deliberately — it is the same cost
the torrent path already pays through TorrServer.

**What would change my mind:** nothing about bandwidth. Only a case where the client itself
is already inside the tunnel, which is not this architecture.

---

## D21 — A SOCKS proxy inside the namespace, not a privileged orchestrator

**Decision:** `jf-netnsproxy.service` runs `orchestrator netns-proxy` — a minimal SOCKS5
CONNECT proxy — inside the `vpntorrent` namespace. The orchestrator dials through it.

**Why:** The orchestrator must stay in the host namespace, because it serves the LAN. A
process cannot enter a network namespace it did not start in without `CAP_SYS_ADMIN`, and
granting the service user that is granting it root — which [D16](#d16--one-root-owned-helper-with-a-closed-verb-set-and-two-layer-config-sanitisation)
exists to avoid. So rather than moving the process, one socket moves.

Alternatives considered and rejected:

- **`ip netns exec` through the privileged helper.** It would mean a sudo verb that runs an
  arbitrary command inside the namespace, which is the exact shape D16 removed.
- **A third-party proxy (tinyproxy, dante).** A package to install, configure, harden and keep
  patched, for ~250 lines of Go that has no configuration file at all.
- **An HTTP `CONNECT` proxy instead of SOCKS.** yt-dlp speaks SOCKS natively, and `socks5h://`
  is a one-character way to say "resolve the hostname at the far end", which is what keeps the
  DNS lookup inside the tunnel.

**Consequence:** an unauthenticated proxy exists on the box. Access is positional and enforced
twice — it binds only the namespace's end of a `/30` and accepts only from the host's end —
and it refuses to connect to any non-public address, so it cannot be turned around into a way
back into the host or the LAN.

**Why it fails closed for free:** it is inside the namespace, so its connections are subject
to the same `iptables OUTPUT DROP` policy as TorrServer's. There is no second kill switch to
keep in sync, because there is no second mechanism.

---

## D22 — yt-dlp as the official binary, with its own scratch directory

**Decision:** The installer fetches the upstream self-contained `yt-dlp_linux` build to
`/usr/local/bin`. It does not use the distribution package or pip.

**Why:** apt's yt-dlp is routinely months out of date, and a stale extractor is precisely the
thing that breaks — sites change their players constantly and "update yt-dlp" is the fix for
most of it. The official build updates itself in place with `yt-dlp -U`, needs no Python on
the box, and is a single binary, which is the same shape as TorrServer and fits the no-Docker
constraint.

**The catch, learned the hard way:** that build is a self-extracting PyInstaller bundle. Every
invocation unpacks about 76 MB into `TMPDIR` before doing any work. The orchestrator runs it
with a deliberately empty environment, so with no `TMPDIR` it falls back to `/tmp` — which on
a stock Ubuntu is a RAM-backed tmpfs. On a box whose `/tmp` was full, this surfaced as
`Failed to extract Cryptodome/Cipher/_ARC4.abi3.so: decompression resulted in return code -1`,
which says nothing whatsoever about disk space.

**Consequence:** `web_sources.temp_dir` defaults to `/var/lib/jellyfreedom/tmp`, the installer
creates it, and `doctor` runs `yt-dlp --version` — which unpacks the whole bundle, and so is a
genuine test of that directory rather than of the file's existence.

---

## D23 — A web source is refused unless it is one seekable file

**Decision:** Only progressive HTTP formats are accepted. A video offered solely as HLS or
DASH is refused with its own error, and so is a live stream.

**Why:** Everything downstream assumes one URL that answers `Range` requests with bytes of a
playable file — forwarding the client's range, reporting `Content-Range`, letting Jellyfin
seek. An adaptive manifest is a playlist of thousands of separately-signed segments; handing
one to Jellyfin as though it were a video file produces a library entry that fails at play,
days after it was added, for a reason nobody can see.

**Consequence:** some videos cannot be added, and the user is told the site is the reason
rather than being given something broken. Supporting them means remuxing segments into a
stream on the fly, which is a real feature and not a small one.

**What would change my mind:** enough sites going adaptive-only that the feature stops being
useful. That is a measurement, not a guess.

## D24 — The installer gives a login-less Prowlarr a login, rather than hiding it on localhost

**Decision:** When Prowlarr has no login, the installer creates one through Prowlarr's own API
(`PUT /api/v1/config/host`: forms login, required for every address), saves it root-only to
`/etc/jellyfreedom/prowlarr-login`, and leaves Prowlarr reachable on the LAN. Only if that
fails does it fall back to binding Prowlarr to `127.0.0.1`. A login the operator set is never
replaced, and a bind already narrowed to localhost is never widened.

**Why:** stock Prowlarr answers on every interface with no login, so any host on the network
could read the API key from `/initialize.json`, and with it every indexer's credentials. From
0.7.1 the installer closed that by binding Prowlarr to localhost. That fixed the leak, but it
broke first-run step 3 on every headless server, the most common way JellyFreedom is run:
"open Prowlarr at `http://<server>:9696` and add an indexer" cannot be done from another
machine, and with zero indexers nothing ever plays. A login closes the same leak without
breaking reachability — verified against Prowlarr 2.7: `/initialize.json` redirects to
`/login`, and the API returns 401 without a key.

**Consequence:** the installer invents a credential, which the 0.7.1 design avoided on
purpose. It is never printed or logged, only written to a root-only file the next steps point
at. An operator who changes it in Prowlarr leaves the file stale, and the docs say so.

**What would change my mind:** a Prowlarr release that stops accepting the change over its
API. The fallback (localhost plus an SSH tunnel) still works then, and the installer says
which path it took.

## D25 — Prowlarr searches through the namespace proxy, confined by a systemd filter

**Decision:** The installer points Prowlarr's proxy setting at `jf-netnsproxy` (SOCKS5, inside
the `vpntorrent` namespace) and gives `prowlarr.service` a drop-in with `IPAddressDeny=any`,
allowing only localhost, link-local, private and CGNAT ranges, IPv6 unique-local, and the
namespace link. FlareSolverr gets no setting and no filter of its own. An operator's own
proxy is left alone and gets no filter; `--prowlarr-direct` opts out and is remembered in
`/etc/jellyfreedom/prowlarr-direct`.

**Why:** At first only torrent traffic was tunnelled, and indexers saw the user's real
address with every search term. That was described as a scoping choice, not a principle; it
became a real cost when a user dropped the router-level VPN that had been covering it, and
some ISPs block indexer sites outright. Two layers, the same shape as the namespace's own
kill switch:

- The proxy is the routing. Its outbound connections are subject to the namespace's
  `OUTPUT DROP`, so a dead tunnel fails a search instead of leaking it, with no second kill
  switch to keep in sync ([D21](#d21--a-socks-proxy-inside-the-namespace-not-a-privileged-orchestrator)).
  Prowlarr's SOCKS5 client sends hostnames, so the indexer's DNS lookup is tunnelled too.
- The filter is what makes it fail closed. A proxy setting can be switched off in the UI and
  the next search would go direct. With the filter, Prowlarr cannot reach any public address
  except through the proxy. It is systemd's cgroup-BPF filter, so it follows the unit across
  restarts and cannot be flushed by a firewall reload, unlike host `iptables` rules.

FlareSolverr's page loads are covered without either. Prowlarr hands FlareSolverr its own
proxy setting with each request (`FlareSolverr.cs`, `GenerateFlareSolverrRequest`), and it
only calls FlareSolverr after receiving a Cloudflare page, which under the filter can only
have come through the proxy. A packet capture of a challenge being solved showed no TCP and
no DNS for the indexer outside the tunnel.

It also showed what is **not** covered: the browser's WebRTC STUN traffic, UDP to Cloudflare
and Google, which a SOCKS5 proxy cannot carry. STUN reveals the home address to the page.
Two cheap fixes were tried and measured, and neither works:

- `SocketBindDeny=ipv4:udp ipv6:udp` on `flaresolverr.service`. Ubuntu builds systemd
  without `BPF_FRAMEWORK`, so the setting is accepted and silently not enforced.
- The Chromium policy `WebRtcIPHandlingPolicy=disable_non_proxied_udp` in
  `/etc/chromium/policies/managed/`. The bundled Chromium reads that directory (a
  `URLBlocklist` there took effect), but the STUN packets went out regardless.

The real fix is network-level: FlareSolverr in the namespace, or a host firewall rule for
its UDP. Both are listed in the roadmap with their costs. This decision ships without either,
because it closes the larger leak (every search term, from every indexer) now.

Alternatives considered and rejected:

- **Prowlarr inside the namespace,** as TorrServer is. A real network-level kill switch, but
  the UI would need a forwarder from the host, and Prowlarr would lose Sonarr/Radarr and any
  indexer on the LAN. More moving parts for the same guarantee.
- **A filter on FlareSolverr too.** It cannot start under one: its bundled
  undetected_chromedriver deletes and re-downloads chromedriver from Google on every start.
- **FlareSolverr inside the namespace.** On a fresh install no tunnel is up, so the
  installer's FlareSolverr probe would fail and walk its browser fallback chain, ending in
  root, for a reason that has nothing to do with the browser.
- **Host `iptables` owner-match rules.** Egress-only, which is nicer for the UI, but they
  need persistence, collide with UFW and firewalld, fail open on a flush, and cannot match a
  FlareSolverr running as root.

**Consequence:** with no tunnel up, Prowlarr cannot test or search any indexer, so first-run
activates the VPN before adding indexers. The filter works in both directions, so Prowlarr's
UI answers only private addresses. LAN apps must be given by IP address or by a `.lan`,
`.local`, `.home.arpa`, `.internal` or `.ts.net` name, because any other name goes to the
proxy, which only dials the public internet. The FlareSolverr indexer proxy is created with
`forceSave`, because Prowlarr's test of it fetches through the tunnel. On a kernel where
systemd cannot enforce `IPAddressDeny`, the installer says so and does not claim
fail-closed.

**What would change my mind:** a Prowlarr release that stops passing its proxy to
FlareSolverr, which would leave Cloudflare-protected indexers solving from the home address.
The filter alone would not catch that, because FlareSolverr is unfiltered. That, or the
WebRTC gap above proving bigger than it looks, would justify moving FlareSolverr into the
namespace despite the start-up problem.
