# VLESS (XRay)

A second, harder-to-fingerprint transport to the same server, alongside
WireGuard — not a replacement for it. Nothing under `wg/` was touched.

**Current state: VLESS+WS on port 443 (no TLS), plus VLESS+gRPC on port
8445** — a third front door for the same account, not a replacement.
Reality (port 8444) was tried, worked, then abandoned — see "Why Reality
was dropped", "Reviving Reality", and "Abandoning Reality" below for the
full arc; `vless_reality_port: 0` in config.yaml keeps it off while
leaving all the code and `entry-config.json`'s Reality inbound in place,
in case it's ever worth retrying. `vless.Config.RealityInboundTag`/
`GrpcInboundTag` empty (the default, when the corresponding port is
0/unset in config.yaml) disables that transport entirely and falls back
to whatever else is enabled — WS at minimum — so this is safe to deploy to
a server that hasn't had `entry-config.json`'s Reality/gRPC inbounds
applied yet.

## What's here

- `vless.go` — provisions/revokes VLESS clients via XRay's own gRPC
  `HandlerService` (not a config-file rewrite + restart, unlike how
  `wg.Manager` manages WireGuard — XRay has no simple reload signal, and its
  own API exists specifically so user changes don't need one) and renders
  the `vless://` links Happ imports.
- `entry-config.json` / `exit-config.json` — the complete, current
  `/usr/local/etc/xray/config.json` for each server. These are what's
  actually authoritative now.
- `setup-xray.sh` — **outdated**, written for an earlier Reality-based
  design. Don't use it to (re)provision ENTRY — deploy `entry-config.json`
  directly (see below). Kept for its systemd/XRay-install steps, which are
  still accurate; only the `config.json` it generates is stale.

## Why Reality was dropped

Not because Reality itself was broken, or because Happ doesn't support it
(it does — Happ is Xray-core-based and handles Reality natively). The
actual failure, found after several rounds of debugging: a stale
`iptables` PREROUTING DNAT rule —

```
DNAT tcp dpt:443 to:77.221.148.146:8443
```

— left over from an earlier debugging session, was silently redirecting
*all* port 443 traffic straight to EXIT before it ever reached ENTRY's own
XRay process. That's why XRay logged nothing for Reality connection
attempts (they never arrived), why `curl`/`openssl` probes hung with no
response, and why the website was unreachable on 443 too — completely
independent of VLESS, Reality, or Happ. See git history / prior
conversation for the full diagnosis; the fix was removing that rule.

**Update — the DNAT wasn't the last of it.** After DNAT removal, WS on 443
*still* failed the same way (zero XRay logs, no response). Root cause,
found via `tcpdump` on ENTRY: XRay's own SYN-ACK replies were going out
`wg1` instead of `ens3`, so clients never received them. Cause: `danted`
(the bot's SOCKS5-to-Telegram relay) runs as `nobody`, and has a mangle
rule marking all `nobody`-owned traffic with `fwmark 0x1` so it routes
through `wg1` to EXIT. XRay, at some point, ended up running as `nobody`
too — so *its* reply traffic got marked and misrouted identically, with no
way for the mark rule to tell the two processes apart. Fixed by giving
XRay its own dedicated system user (`xray`, via a systemd `User=` override
+ `AmbientCapabilities=CAP_NET_BIND_SERVICE` to keep binding port 443
working) — no changes needed to the mark rule, `ip rule`, or table `51820`
at all, since the fix is precisely to stop XRay from matching the
`--uid-owner nobody` selector that rule was always meant to apply only to
`danted`.

**This means plain WS was never actually necessary** — this bug is
protocol-agnostic (a UID-based mark rule doesn't know or care what's
riding on top of the TCP connection), so it explains every "zero logs, no
response" failure across this entire investigation: port 8444, Reality on
443, and WS on 443 alike. Reality would very likely have worked fine the
whole time once *this* was fixed. Whether to revert to Reality (stronger
DPI resistance) or stay on WS (already working, simpler) is a real
decision worth making deliberately now that the actual blocker is gone —
not something this file is deciding for you. If reverting: the Reality key
material is still intact in `config.yaml`, unused.

**For future debugging on this box**: `nobody` is now used by `danted`
only — if any other daemon on ENTRY ever gets configured to run as
`nobody` too, it will silently inherit this exact same misrouting, since
the mark rule can't distinguish by anything other than UID. Give new
daemons their own dedicated users rather than defaulting to `nobody`.

## Reviving Reality

Done: Reality is back, on its own port (8444) alongside WS on 443 rather
than replacing it — `vless.Manager.AddUser`/`RemoveUser` register/remove
every client on both inbounds, so one UUID works over either transport
(see `GenerateExitConfigs`, which now emits a WS link and a Reality link
per location). A user's subscription doubles from 5 links to 10 as a
result — both are the same account, not two accounts to manage.

**No XTLS Vision flow — tried, dropped.** The first deploy used
`flow: xtls-rprx-vision` on the Reality inbound: handshake completed,
some traffic reached EXIT, then XRay closed the connection to the client
with FIN after a few packets, no XRay log line either way (looked
identical to "Why Reality was dropped" above, but wasn't the same bug —
neither DNAT nor the `nobody` UID issue were present this time). Root
cause, confirmed directly in xray-core's own source
(`proxy/vless/inbound/inbound.go`): Vision flow unconditionally rejects
any UDP sub-request over the connection —
`case protocol.RequestCommandUDP: return errors.New(flow + " doesn't
support UDP")` — which real client traffic (Happ needs UDP for at least
DNS through the tunnel) hits in practice even when a single quick manual
test connection doesn't. Vision's other half, a direct socket splice
bypassing XRay's own buffers, is an optimization for terminating the real
destination directly — it doesn't apply the way it's meant to here
anyway, since ENTRY always re-encapsulates into a fresh, separate VLESS
connection toward EXIT regardless (see "The ENTRY→EXIT hop" below).
Reality's own anti-probing masquerade works fully without Vision — plain
`flow: ""` is a normal, fully-supported path in xray-core, not a degraded
fallback. **Don't re-add Vision here without re-reading this paragraph
first** — it reproduces this exact failure.

**Before deploying**, re-verify the two things that broke Reality last
time haven't regressed on ENTRY — a regression here reproduces the exact
same symptom and gets mis-blamed on Reality/Happ a second time:

1. `iptables -t nat -L PREROUTING -n -v` — no DNAT rule for port 443 (or
   any other port this now touches).
2. `systemctl show xray -p User` (or check the unit file directly) — XRay
   must be running as its own dedicated user, not `nobody` or `root`.

**Deploy steps:**

1. Generate a fresh Reality keypair — either `xray x25519` on ENTRY, or
   trust the one already baked into this repo's `entry-config.json`
   (public half in `config.yaml`'s `vless_public_key`, matching private
   half below). **The private key must go directly into ENTRY's
   `/usr/local/etc/xray/config.json` — never into `config.yaml` or any
   other file this repo tracks in git.**
2. In `entry-config.json`'s new `vless-reality-in` inbound, replace
   `"REPLACE_WITH_PRIVATE_KEY_SEE_DEPLOY_NOTES"` with the real private
   key, then deploy:
   ```
   scp vless/entry-config.json root@91.107.126.96:/usr/local/etc/xray/config.json
   ssh root@91.107.126.96 'systemctl restart xray && systemctl --no-pager status xray'
   ```
3. Confirm XRay actually bound the new port: `ss -tlnp | grep :8444` on
   ENTRY should show XRay's PID (same one holding :443).
4. Make sure port 8444 is open in whatever firewall/security-group sits in
   front of ENTRY — a new port needs an explicit allow rule same as any
   other.
5. Set `xray_enabled: true` (already is) and `vless_reality_port: 8444` in
   this app's own `config.yaml`, then restart `oxy`. `vless_sni`,
   `vless_fingerprint`, `vless_public_key`, `vless_short_id` must match
   `entry-config.json`'s `realitySettings` exactly, field for field.
6. `GET /api/vless?token=<a real token>` — should now provision both
   inbounds; fetch `/api/sub?token=...`, base64-decode it, and confirm it
   contains 10 lines (5 `security=none&type=ws`, 5
   `security=reality&type=tcp`) instead of 5.
7. Import the Reality link into Happ and confirm it connects — this is a
   genuinely new link format, so this is the first real end-to-end test of
   whether Happ actually likes it (per "Why Reality was dropped" above,
   there's good reason to expect yes, but it was never actually confirmed
   post-fix).

**Masquerade target (`sni`/`dest`)**: `www.microsoft.com` — must be a
real, independent, TLS 1.3-serving site, never this service's own domain
(Reality "borrows" that site's actual certificate/handshake for anyone
probing without the right key — impersonating your own domain proves
nothing to a prober and defeats the entire mechanism). Swappable later by
changing `dest`/`serverNames` in `entry-config.json` and `vless_sni` in
`config.yaml` together — they must always match.

**If Reality still doesn't connect after all of the above**: don't
re-litigate "does Happ support Reality" (it does, confirmed independently
of this codebase) — go straight to `journalctl -u xray -f` on ENTRY while
testing, same as the WS investigation above. Zero log lines for the
connection attempt means traffic still isn't reaching XRay at all (repeat
the two preconditions above); log lines with a TLS/handshake error mean
the `dest`/`serverNames`/`shortIds`/`privateKey` don't actually match what
the client is presenting.

## Abandoning Reality

Reality did eventually connect end to end (see "No XTLS Vision flow"
above for the specific bug that blocked it at first), but kept surfacing
enough follow-on issues in production that it wasn't worth the ongoing
cost relative to a plain, boring alternative — VLESS+gRPC (below), which
needs no keys, no masquerade target to maintain, and no XTLS edge cases.

**Reality is disabled, not removed**: `vless_reality_port: 0` in
`config.yaml` is the only thing that actually turns it off — main.go
leaves `vless.Config.RealityInboundTag` empty, which makes
`inboundRegistrations()` skip it entirely (no new user ever gets
registered on `vless-reality-in` again) and `GenerateExitConfigs` stop
emitting Reality links. `entry-config.json`'s `vless-reality-in` inbound,
the Go code in `vless.go`, and the key material in `config.yaml` are all
left in place untouched, specifically so reviving it later (if the
tradeoff ever looks different) is a config flip plus a restart, not a
rebuild from scratch. Existing users' Reality registrations in XRay's live
memory will quietly stop being refreshed by `SyncUsers` and disappear on
XRay's next restart — expected, not a bug, for a transport nobody's
`GenerateExitConfigs` output points at anymore.

## Adding gRPC

VLESS+gRPC on port 8445 (`vless-grpc-in`) — plain VLESS over HTTP/2, no
TLS, no Reality keys, alongside WS. Confirmed in xray-core's own source
(`transport/internet/grpc/hub.go`) that its gRPC server only attaches TLS
credentials when a TLS block exists in `streamSettings` — with `security:
"none"` (no such block), it runs unencrypted (h2c), so this needs no
certificate at all, same operational simplicity as WS.

Structurally identical to how Reality was added: `vless.Config.GrpcInboundTag`/
`GrpcPort`/`GrpcServiceName`, `inboundRegistrations()` includes the gRPC
tag whenever `GrpcInboundTag` is set, `grpcLinkFor` renders the client
link, `GenerateExitConfigs` appends one gRPC link per location alongside
WS. No flow/UDP concerns here at all — gRPC's `network` type doesn't
touch XTLS, so none of the Reality-specific failure modes above apply.

`vless_grpc_service_name` must match `streamSettings.grpcSettings
.serviceName` in `entry-config.json` exactly (currently `"vless-grpc"` —
can be any string, it's not a secret, just a path component of the gRPC
service). Deploy the same way as Reality was: update `entry-config.json`,
`scp`/restart XRay on ENTRY, set `vless_grpc_port: 8445` in `config.yaml`,
restart `oxy`. Whether Happ's UI actually exposes gRPC as a transport
option hasn't been independently confirmed the way the multi-link
subscription format and Reality support were — this needs a real
end-to-end test, same as Reality did.

## Tradeoff: the website no longer shares port 443

Reality's `dest`-fallback let non-VLESS traffic on 443 transparently reach
nginx, so the site was reachable on the standard port. Plain WS has no
equivalent mechanism (fallbacks are a TLS-paired feature) — XRay now owns
443 exclusively for VLESS+WS, and **nginx serves the website on 8443 only**.
Visiting `https://oxyproxy.online` with no port will not reach the site;
it needs `https://oxyproxy.online:8443` explicitly. If standard-port
website access matters enough to bring back, the path is VLESS+WS+TLS with
nginx doing HTTP-layer path routing (`location /ws { proxy_pass ... }` to
XRay, everything else to the site) — not implemented here since it wasn't
asked for, but it's a smaller step than Reality was.

## ENTRY server (`entry-config.json`)

The complete file for `/usr/local/etc/xray/config.json` on ENTRY
(`91.107.126.96`). I have no SSH/network access to that server — apply it
yourself:

```
scp vless/entry-config.json root@91.107.126.96:/usr/local/etc/xray/config.json
ssh root@91.107.126.96 'systemctl restart xray && systemctl --no-pager status xray'
```

What it sets up:
- `dokodemo-door` API inbound on `127.0.0.1:10085` (matches `xray_api_addr`)
- VLESS inbound on `0.0.0.0:443`, tag `vless-in`, `streamSettings.network:
  "ws"`, `security: "none"`, `wsSettings.path: "/ws"` — must match
  `vless_ws_path` in `config.yaml` exactly, or clients connect to the wrong
  path and get rejected
- clients have **no `flow` field** — Vision flow doesn't apply without
  TLS/Reality underneath, and `vless.Manager.AddUser` no longer registers
  one either (see "A latent mismatch this fixed, twice" below)
- a **`vless` outbound** (tag `to-exit`) — ENTRY acting as a VLESS *client*
  toward EXIT, not the `freedom`+`redirect` blind byte-relay this used to
  be. See "The ENTRY→EXIT hop was never actually working" below for why
  that distinction matters and isn't just a style preference.
- an explicit routing rule sending `vless-in` traffic to `to-exit`

**`vless.Config.InboundTag` default is `vless-in`** — if you rename the tag
in `config.json`, update `vless.go`'s default (or set it explicitly) too,
or `AddUser`/`RemoveUser` will fail against a tag that no longer exists.

**Since XRay now owns port 443 exclusively**, confirm nothing else is bound
there before restarting (nginx should already be off 443 from the Reality
setup — `ss -tlnp | grep :443` should show only XRay's PID).

### A latent mismatch this fixed, twice

Two rounds ago, `vless.Manager.AddUser` was unconditionally registering
every client with `Flow: "xtls-rprx-vision"` via XRay's gRPC API — a
default that made sense for Reality, but was actually already present
*before* Reality was turned on, back when the inbound was plain
`security=none` TCP. That mismatch (server requiring Vision, client not
offering it) is a plausible contributor to VLESS never working reliably
even in that earliest phase. There's no `Flow` config field at all
anymore (see "No XTLS Vision flow" above for the rest of that story) —
every registration always uses flow `""`, and `NewManager` still doesn't
default `Fingerprint` either, left empty unless a caller sets it
explicitly, which is correct for WS and means this class of mismatch can't
silently reappear by omission.

## Runtime config (`config.yaml`)

```yaml
xray_enabled: true
xray_api_addr: "127.0.0.1:10085"
vless_public_host: "oxyproxy.online"   # plain A record at ENTRY, no CDN needed
vless_port: 443
vless_ws_path: "/ws"
vless_uuid: "79061cd1-6920-42a9-bfc6-57ed45a5552a"   # seed/test client only, see below
# Reality — DISABLED (0). Fields kept, not deleted; see "Abandoning Reality" above.
vless_reality_port: 0
vless_fingerprint: "chrome"
vless_public_key: "gfTPaD-2EoEyrnxx8m6sTJwyVSz6YUGAER2HAOrzPVo"
vless_short_id: "40ef17d5d9ef84f5"
vless_sni: "www.microsoft.com"
# gRPC — 0/omitted keeps it fully off; see "Adding gRPC" above.
vless_grpc_port: 8445
vless_grpc_service_name: "vless-grpc"
```

`vless_uuid` is **not read by the Go backend** — it's only a seed/test
client value for XRay's own `config.json`. Every real user gets their own
UUID via `Manager.RotateConfig`, stored as `db.User.VlessUUID`.

If `xray_enabled` is `false` (or XRay isn't reachable at `xray_api_addr`
yet), `main.go` logs a warning and runs with a `nil` VLESS manager —
`GET /api/vless` then answers `503`, and everything else (WireGuard,
payments, the bot) is unaffected.

## Verifying it end to end

1. `iptables -t nat -L PREROUTING -n -v` on ENTRY — confirm no DNAT for
   port 443 exists (see "Why Reality was dropped" above; this is the
   single most likely thing to break this again).
2. `ss -tlnp | grep :443` — should show XRay's PID only, nginx not present.
3. `GET /api/vless?token=<a real token>` on the running `oxy` binary
   (`xray_enabled: true`) — provisions a UUID and returns
   `vless://...?type=ws&path=%2Fws&security=none#Oxy%20Proxy`.
4. Import that link into Happ and confirm it connects. This is a **new**
   link format (again) — anyone with an old Reality-format link needs a
   fresh one; the bot/cabinet already serve whatever `GenerateConfig`
   currently renders, no separate rollout mechanism needed, but consider
   proactively notifying active subscribers since they won't get the new
   link until they next open the bot/cabinet themselves.

## EXIT server (`exit-config.json`)

### The ENTRY→EXIT hop was never actually working

Previously documented here as "unaffected" by anything happening on
ENTRY's client-facing side, since the hop supposedly happens "after ENTRY
has already processed the VLESS request." That statement was wrong, and
was never actually verified end-to-end — it went unnoticed because the
UID/fwmark misrouting bug (see the WS section above) meant no real client
traffic ever reached this stage in the first place, on any port, across
every debugging round before this one.

The actual problem: `freedom` + `redirect` does a blind, protocol-unaware
byte relay to a *fixed* destination. Once ENTRY's VLESS inbound
decapsulates a client's request, all that's left is the client's raw
application bytes — the client's own actual requested destination has
already been discarded, replaced by the fixed `redirect` target. Sending
those raw bytes to EXIT's **VLESS inbound**, which expects a real VLESS
handshake carrying a destination, was never going to work regardless of
whether the transport on either end was TCP, WS, or anything else —
matching WS on both sides (an earlier attempt at fixing this) addressed
the symptom of the moment, not the cause.

**Fix:** ENTRY's outbound is now a real `vless` outbound (tag `to-exit`) —
XRay itself acting as a VLESS *client* toward EXIT, re-encapsulating the
decapsulated client data into a fresh VLESS request that correctly carries
the real destination again. This hop is plain TCP, no TLS/Reality/WS —
it's a private link between two servers you control, not client-facing,
so there's no censorship-resistance need on this specific leg.

**This also means EXIT's client list no longer needs real subscribers'
UUIDs at all.** Nothing in this Go backend ever managed EXIT's client list
to begin with (`vless.Manager` only talks to ENTRY's own local XRay API) —
so the two UUIDs previously here, despite being real, working subscriber
UUIDs on ENTRY, were never actually the mechanism authenticating real
users to EXIT. EXIT now trusts exactly one dedicated relay identity from
ENTRY; real per-user authentication already happens correctly at ENTRY's
own inbound, which is the only place it ever needs to happen.

EXIT runs a plain VLESS inbound (no Reality/TLS, `"decryption": "none"`) on
port 8443, receiving only ENTRY's relayed connections — never real
subscriber traffic directly.

```
scp vless/exit-config.json root@77.221.148.146:/usr/local/etc/xray/config.json
ssh root@77.221.148.146 'systemctl restart xray && systemctl --no-pager status xray'
```

Deploy ENTRY's updated config (new `to-exit` outbound) at the same time —
a half-deployed state (old ENTRY outbound against new EXIT client list, or
vice versa) won't authenticate:

```
scp vless/entry-config.json root@91.107.126.96:/usr/local/etc/xray/config.json
ssh root@91.107.126.96 'systemctl restart xray && systemctl --no-pager status xray'
```

### Outbound: direct via enp0s3, not wg0 — reverted

This outbound used to bind to `wg0` via `streamSettings.sockopt.interface`
(XRay's `SO_BINDTODEVICE`, confirmed against xray-core's own source,
`transport/internet/sockopt_linux.go`) — that's now removed. Same pattern
as the `to-exit` outbound fix above: this setting went unexercised by real
traffic until the ENTRY→EXIT relay actually started working, at which
point it turned out to route every real client's traffic through the wg0
tunnel instead of straight out to the internet — invisible to `ip rule`/
`iptables` diagnostics, since `SO_BINDTODEVICE` happens entirely inside
XRay's own process and never touches the kernel's routing-table selection.
The outbound now has no `streamSettings` at all, so it uses whatever the
system's normal default route is — `enp0s3`, since that's the interface
holding the public IP.

If wg0 (or something like it) is ever needed again for a *specific*
reason — e.g. mirroring what `wg1`/`danted` do on ENTRY for the bot's
Telegram access — reintroduce the sockopt binding deliberately for that
one reason, and verify it end-to-end with `tcpdump` before trusting it,
rather than assuming it's correct because it was written down.

### Verifying

The previous version of this section suggested testing via a SOCKS5
listener on ENTRY at port `10808` — that was never actually wired up
anywhere in this config and shouldn't be trusted; likely part of how the
ENTRY→EXIT link went untested for this long. Use the real path instead:

1. On EXIT: `journalctl -u xray -f`, then trigger a connection through the
   full chain (a real Happ client, or the raw WS test from earlier in this
   file). A working relay shows an `accepted` line for the `vless-exit`
   inbound with source `91.107.126.96` (ENTRY's IP) — if nothing shows up
   here at all, the problem is on ENTRY's `to-exit` outbound, not EXIT.
2. On ENTRY: `journalctl -u xray -f` during the same test — look for
   errors specifically from the `to-exit` outbound (e.g. connection
   refused/reset toward `77.221.148.146:8443`) rather than from the
   `vless-in` inbound; that split tells you which leg of the relay is
   actually broken if it still isn't working after deploying both files.
3. Once traffic reaches EXIT successfully, confirm it egresses via
   `enp0s3` (EXIT's public-IP interface) and not `wg0` — `tcpdump -i any
   host <a real destination the client is browsing>` on EXIT should show
   the outbound SYN on `enp0s3` with source `77.221.148.146`, not on `wg0`
   with source `10.67.0.1`. (Unrelated to `danted`'s own SOCKS5 listener
   on `127.0.0.1:1080`, which is the bot's Telegram-bypass path through
   `wg1` on ENTRY — a completely separate tunnel/purpose from this
   VLESS data plane.)
