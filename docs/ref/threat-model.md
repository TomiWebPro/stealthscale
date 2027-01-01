# Threat Model — Reality Deployment

This document tracks the stealth properties of StealthScale's `reality_xtls`
transport (`VLESS + Reality` via `github.com/xtls/reality` + `utls`), the
hardened defaults that keep the host unexposed, and what remains visible to an
observer.

## What Reality and the hardened defaults hide

- **Single shared `:443` Reality listener** (`hscontrol/xray/server.go`
  `buildRealityConfig` → `reality.Server`): steals the live TLS handshake of
  `xray.reality.dest` (default `www.cloudflare.com:443`).
  `xray.reality.server_names` defaults strictly to `["www.cloudflare.com", "cloudflare.com"]`
  and validation rejects unrelated SNIs (e.g. `www.microsoft.com` paired with
  `www.cloudflare.com:443`) so active probes cannot provoke an SNI-mismatch
  TLS alert.
- **Vision packet-length padding, chaff & post-handshake ticket mimicry**
  (`hscontrol/xray/vision.go`, `hscontrol/xray/decoy.go`):
  - `flow=xtls-rprx-vision` is implemented for exit TCP and DNS streams (and
    auto-enabled on `reality_xtls`). Handshake/TLS-in-TLS frames are padded to
    randomized `[900..1400]` bytes, small packets (`<512B`, including DNS
    queries) receive randomized padding, and jittered cover/chaff frames
    (`visionCmdChaff`) obscure request/response correlation.
  - `PrimePostHandshakeRecordsLens` replaces `reality.DetectPostHandshakeRecordsLens`
    and probes `dest` strictly through `rc.DialContext` so `xtls/reality` replays
    authentic `NewSessionTicket` record counts and lengths on the very first
    handshake without leaking the server's IP.
  - On failed Reality verification with a real decoy cert, `spiderDecoy`
    (`hscontrol/xray/reality_client.go`) honors negotiated ALPN (`h2` vs
    `http/1.1`), sends browser-matching headers (`User-Agent`, `Accept-Language`,
    `Sec-Fetch-*`), and fetches `SpiderX` plus up to 3 same-origin assets with
    randomized pacing (zero redirects, zero external hosts, 64 KiB/3 s cap).
- **Zero direct decoy egress (optional strict proxy)** (`hscontrol/xray/decoy.go`):
  `xray.reality.decoy_proxy` (`socks5://`, `socks5h://`, `http://`, `https://`)
  routes `MirrorConn`, `ProbeRealityDest`, and post-handshake ticket priming
  through an upstream proxy with remote DNS (`socks5h://`) and zero direct
  fallback; `require_decoy_proxy: true` fails closed if unset or unreachable.
- **Replay, downgrade & short-ID hardening**: `reality.Config` enforces
  `MinClientVer: [1, 0, 0]` and `MaxTimeDiff: 2m`. When `xray.stealth.enforce: true`
  (default), server startup and per-node WebUI overrides reject non-`reality_xtls`
  modes and empty/all-zero `short_id`/`short_ids`.
- **Control-plane, ACME & OIDC suppression**: `listen_addr` and
  `metrics_listen_addr` default to `127.0.0.1` (`Dockerfile` exposes only
  `443/tcp`). When `xray.stealth.enforce_control: true` (default):
  - `/ts2021`, `/version`, `/verify`, `/apple`, `/windows`, and OpenAPI/docs
    routes return `404`.
  - `tls_letsencrypt_hostname` fails closed unless
    `tls_letsencrypt_allow_ct_exposure: true` (prevents accidental domain
    publication in public CT logs).
  - `oidc.issuer` fails closed unless `oidc.allow_external_in_stealth: true`;
    when enabled, `oidc.proxy_url` routes discovery, token exchange, JWKS, and
    userinfo calls through a proxy with zero direct fallback.
- **Secret hygiene**: supports `xray.secret_path` /
  `xray.reality.private_key_path` (POSIX `0600` check + `clear(buf)` zeroization),
  `--authkey-file`, `--vless-uri-file`, and `--api-key-file` (accepting `-` for
  stdin), emits warnings when secrets are passed via CLI argv, and redacts
  `ShortID`, `ShortIDs`, `Secret`, `PrivateKey`, `DecoyProxy` credentials, and
  `OIDC.ProxyURL` credentials in config dumps.
- **Fail-closed DERP, STUN, telemetry, metrics & WebUI**: unchanged hardened
  defaults (`disable_check_updates: true`, `logtail.enabled: false`,
  `log.redact_client_ips: true`, no Google Fonts, unconditional
  `Referrer-Policy: no-referrer`, `/metrics` restricted to loopback/CGNAT with
  no `dest`/`sni` labels, decoupled WebUI auth, `sessionStorage` API keys,
  loopback/token-guarded `/web/api/setup`).

## Routing network activity over VLESS+Reality+Vision

Enable `xray.exit_node.enabled: true` on the coordinator/exit node, then run:

```shell
# Local SOCKS5 + HTTP CONNECT + UDP/TCP DNS forwarder
STEALTHSCALE_VLESS_URI="$(stscale nodes vless <id> --one-line)" \
  stscale proxy --listen 127.0.0.1:1080 --dns-listen 127.0.0.1:5353

# Or kernel TUN interface (gVisor netstack -> VLESS+Reality+Vision; requires
# root/CAP_NET_ADMIN on Unix or Administrator + wintun.dll on Windows)
STEALTHSCALE_VLESS_URI="$(stscale nodes vless <id> --one-line)" \
  stscale proxy --tun stscale0 --listen ""
```

or pass `--socks-addr`, `--dns-addr`, and/or `--tun` to `stscale up`.
Non-DNS UDP entering the TUN interface is dropped fail-closed (never leaked
directly); port-53 DNS queries tunnel over VLESS+Reality+Vision to
`xray.exit_node.dns_upstream` (default DoH).

## Residual risks & operational notes

- **TUN OS routing / privileges**: creating a real kernel TUN device requires
  OS privileges (`CAP_NET_ADMIN`/root on Linux/macOS/FreeBSD, Administrator +
  `wintun.dll` on Windows) and configuring OS routes/DNS to point at the TUN
  interface.
- **Proxy opt-in for decoy & OIDC**: `decoy_proxy` and `oidc.proxy_url` are
  empty by default so single-node deployments boot without an external relay;
  set `xray.reality.decoy_proxy` + `require_decoy_proxy: true` if the server IP
  must never dial `dest` directly.
- **Opt-in ACME / OIDC**: explicitly enabling
  `tls_letsencrypt_allow_ct_exposure: true` or
  `oidc.allow_external_in_stealth: true` re-introduces CT-log or external IdP
  exposure by design.
- **Client-side TLS resumption**: Reality authenticates via `SessionId`, so
  clients cannot present a real TLS 1.3 PSK `pre_shared_key` on Reality
  connections without modifying the Reality protocol; post-handshake
  `NewSessionTicket` record lengths are matched server-side, and genuine
  `ClientSessionCache` reuse is performed on decoy-probing sessions.

## CI Attack-Surface Audit

CI enforces both static and dynamic regression checks:

- `scripts/stealth_audit.py` — 19 static checks covering external fonts,
  mismatched default `server_names`, `disable_check_updates`, loopback defaults,
  Dockerfile `EXPOSE`, `/metrics` protection, `short_id` logging, `hmac.Equal`,
  `X-Forwarded-Proto`, `localStorage`, decoupled WebUI auth, STUN gating,
  `InsecureSkipVerify`, `log.redact_client_ips`, branding, `Referrer-Policy`,
  global `http.Get`, forbidden `reality.DetectPostHandshakeRecordsLens`,
  ACME/OIDC fail-closed defaults, secret redaction in config dumps, and Vision
  framing.
- `hscontrol/servertest/stealth_audit_test.go`, `hscontrol/debug_test.go`,
  `hscontrol/xray/vision_test.go`, `hscontrol/xray/decoy_test.go`, and
  `hscontrol/xray/tun_test.go` — live adversarial Reality probes, Vision
  padding/chaff checks, decoy SOCKS5/HTTP CONNECT proxy & ticket-priming checks,
  TUN fail-closed DNS/UDP tests, ACME/OIDC/short-ID/secret validation, STUN/DERP
  gating, WebUI hardening, SSRF blocking, and end-to-end SOCKS5/HTTP CONNECT/DNS
  tunneling.
