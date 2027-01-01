#!/usr/bin/env python3
"""Static attack-surface audit for StealthScale.

Exits non-zero if any audited stealth, privacy, or exposure regression
reappears in the repository. Designed to run in CI on every push and PR.
"""

from __future__ import annotations

import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent


def read_text(rel: str) -> str:
    return (ROOT / rel).read_text(encoding="utf-8", errors="replace")


def non_test_go_files(*dirs: str) -> list[pathlib.Path]:
    out: list[pathlib.Path] = []
    for d in dirs:
        base = ROOT / d
        if not base.exists():
            continue
        for p in base.rglob("*.go"):
            if p.name.endswith("_test.go"):
                continue
            out.append(p)
    return sorted(out)


def check_absent(
    findings: list[str],
    rel_paths: list[pathlib.Path] | list[str],
    pattern: str,
    message: str,
    *,
    regex: bool = False,
    skip_comments: bool = False,
) -> None:
    rx = re.compile(pattern) if regex else None
    for item in rel_paths:
        p = item if isinstance(item, pathlib.Path) else ROOT / item
        rel = p.relative_to(ROOT).as_posix()
        text = p.read_text(encoding="utf-8", errors="replace")
        for lineno, line in enumerate(text.splitlines(), start=1):
            if skip_comments:
                s = line.strip()
                if s.startswith("//") or s.startswith("#") or s.startswith("/*") or s.startswith("*"):
                    continue
            hit = bool(rx.search(line)) if rx else (pattern in line)
            if hit:
                findings.append(f"{rel}:{lineno}: {message}: {line.strip()}")


def check_contains(findings: list[str], rel: str, pattern: str, message: str) -> None:
    text = read_text(rel)
    if pattern not in text:
        findings.append(f"{rel}: missing required hardening: {message}")


def main() -> int:
    findings: list[str] = []
    go_files = non_test_go_files("hscontrol", "cmd")

    # 1. No external Google Fonts or third-party CDN leaks in HTML templates or frontend.
    check_absent(
        findings,
        non_test_go_files("hscontrol/templates")
        + [
            "hscontrol/webui/frontend/index.html",
            "hscontrol/webui/frontend/auth.html",
            "hscontrol/webui/frontend/app.js",
            "hscontrol/webui/frontend/style.css",
        ],
        r"fonts\.googleapis\.com|fonts\.gstatic\.com|cdn\.jsdelivr\.net|unpkg\.com",
        "external third-party font/CDN reference leaks visitor IP/referrer",
        regex=True,
    )

    # 2. No mismatched www.microsoft.com decoy in production defaults.
    for rel in [
        "config-example.yaml",
        "hscontrol/types/config.go",
        "hscontrol/xray/server.go",
    ]:
        text = read_text(rel)
        for lineno, line in enumerate(text.splitlines(), start=1):
            stripped = line.strip()
            if stripped.startswith("//") or stripped.startswith("#"):
                continue
            if "www.microsoft.com" in stripped or '"microsoft.com"' in stripped:
                findings.append(
                    f"{rel}:{lineno}: mismatched microsoft.com decoy in config/server default: {stripped}"
                )

    # 3. Outbound GitHub update check must default to disabled (true).
    check_contains(
        findings,
        "hscontrol/types/config.go",
        'viper.SetDefault("disable_check_updates", true)',
        "disable_check_updates must default to true",
    )
    check_contains(
        findings,
        "hscontrol/types/config.go",
        'DisableUpdateCheck: viper.GetBool("disable_check_updates")',
        "LoadServerConfig must read disable_check_updates instead of hardcoding false",
    )
    check_absent(
        findings,
        ["config-example.yaml"],
        r"^\s*disable_check_updates:\s*false\b",
        "config-example.yaml must not enable GitHub update checks",
        regex=True,
    )

    # 4. Safe loopback defaults for control/metrics listeners and no public Dockerfile ports beyond 443.
    check_contains(
        findings,
        "hscontrol/types/config.go",
        'viper.SetDefault("listen_addr", "127.0.0.1:8080")',
        "listen_addr must default to loopback",
    )
    check_contains(
        findings,
        "hscontrol/types/config.go",
        'viper.SetDefault("metrics_listen_addr", "127.0.0.1:9090")',
        "metrics_listen_addr must default to loopback",
    )
    dockerfile_text = read_text("Dockerfile")
    for lineno, line in enumerate(dockerfile_text.splitlines(), start=1):
        if line.strip().upper().startswith("EXPOSE "):
            ports = set(line.strip().split()[1:])
            forbidden = ports - {"443/tcp"}
            if forbidden:
                findings.append(
                    f"Dockerfile:{lineno}: EXPOSE must only list 443/tcp (found {sorted(forbidden)})"
                )

    # 5. /metrics must remain protected by protectedDebugHandler and omit dest/sni labels.
    check_contains(
        findings,
        "hscontrol/debug.go",
        'debugMux.Handle("/metrics", protectedDebugHandler(promhttp.Handler()))',
        "/metrics must be wrapped in protectedDebugHandler",
    )
    check_absent(
        findings,
        ["hscontrol/xray/server.go"],
        '[]string{"dest", "sni"',
        "Prometheus metrics must not leak Reality dest/sni labels",
    )

    # 6. No short_id logged at Info level.
    check_absent(
        findings,
        ["hscontrol/xray/server.go"],
        'Str("short_id", cfg.Reality.ShortID)',
        "short_id must not be logged in startup logs",
    )

    # 7. Constant-time HMAC comparison in Reality client verification.
    check_absent(
        findings,
        ["hscontrol/xray/reality_client.go"],
        "bytes.Equal(h.Sum(nil)",
        "Reality certificate HMAC verification must use hmac.Equal, not bytes.Equal",
    )

    # 8. No spoofable X-Forwarded-Proto trust for WebUI cookies, and no localStorage API keys.
    check_absent(
        findings,
        ["hscontrol/webui/session.go"],
        "X-Forwarded-Proto",
        "WebUI session cookies must not trust spoofable X-Forwarded-Proto",
        skip_comments=True,
    )
    check_absent(
        findings,
        ["hscontrol/webui/frontend/app.js", "hscontrol/webui/frontend/auth.html"],
        'localStorage.getItem("stscale_apikey")',
        "API keys must not be persisted in localStorage",
    )
    check_absent(
        findings,
        ["hscontrol/webui/frontend/app.js", "hscontrol/webui/frontend/auth.html"],
        'localStorage.setItem("stscale_apikey"',
        "API keys must not be persisted in localStorage",
    )

    # 9. WebUI auth must not be coupled to xray.stealth.enforce (DERP gating).
    check_absent(
        findings,
        ["hscontrol/webui/webui.go"],
        "cfg.XRay.Enabled && cfg.XRay.Stealth.Enforce && cfg.XRay.Stealth.EnforceControl",
        "WebUI auth must not silently disable when DERP gating (Enforce) is off",
    )

    # 10. STUN must be gated on stealth readiness, not unconditionally started.
    check_absent(
        findings,
        ["hscontrol/app.go"],
        "go h.DERPServer.ServeSTUN()",
        "ServeSTUN must be passed a context and stealth gate callback",
    )

    # 11. Client tls/xtls dial must not hardcode InsecureSkipVerify: true.
    check_absent(
        findings,
        ["hscontrol/xray/client.go"],
        "InsecureSkipVerify: true,",
        "DialVLESS tls/xtls modes must not unconditionally skip certificate verification",
    )

    # 12. Redact client IPs by default.
    check_contains(
        findings,
        "hscontrol/types/config.go",
        'viper.SetDefault("log.redact_client_ips", true)',
        "log.redact_client_ips must default to true",
    )

    # 13. No stray StealthScale branding on standalone login page.
    check_absent(
        findings,
        ["hscontrol/webui/frontend/auth.html"],
        "StealthScale Admin",
        "login page title/copy must not fingerprint the server as StealthScale Admin",
    )

    # 14. Ensure Referrer-Policy is set unconditionally in securityHeaders.
    sec_fn = read_text("hscontrol/app.go")
    m = re.search(r"func securityHeaders\(.*?\n\}", sec_fn, re.S)
    if not m:
        findings.append("hscontrol/app.go: could not locate securityHeaders function")
    else:
        body = m.group(0)
        idx_ref = body.find('h.Set("Referrer-Policy", "no-referrer")')
        idx_ctrl = body.find("isControlPlanePath(r.URL.Path)")
        if idx_ref == -1 or (idx_ctrl != -1 and idx_ref > idx_ctrl):
            findings.append(
                "hscontrol/app.go: Referrer-Policy: no-referrer must be set before isControlPlanePath early return"
            )

    # 15. Ensure no production Go code outside explicit opt-ins calls http.Get directly.
    check_absent(
        findings,
        go_files,
        r"\bhttp\.Get\(",
        "avoid global http.Get (bypasses explicit TLS/Reality/proxy controls)",
        regex=True,
        skip_comments=True,
    )

    # 16. Ensure reality.DetectPostHandshakeRecordsLens (bypasses DialContext) is never called.
    check_absent(
        findings,
        non_test_go_files("hscontrol"),
        "reality.DetectPostHandshakeRecordsLens(",
        "use PrimePostHandshakeRecordsLens so post-handshake probing honors decoy_proxy",
    )

    # 17. ACME CT-log exposure and external OIDC must default to disabled under enforce_control.
    check_contains(
        findings,
        "hscontrol/types/config.go",
        'viper.SetDefault("tls_letsencrypt_allow_ct_exposure", false)',
        "tls_letsencrypt_allow_ct_exposure must default to false",
    )
    check_contains(
        findings,
        "hscontrol/types/config.go",
        'viper.SetDefault("oidc.allow_external_in_stealth", false)',
        "oidc.allow_external_in_stealth must default to false",
    )

    # 18. Debug config dump must redact ShortID, ShortIDs, DecoyProxy, and OIDC.ProxyURL.
    check_contains(
        findings,
        "hscontrol/app.go",
        'cfgCopy.XRay.Reality.ShortID = "<redacted>"',
        "STEALTHSCALE_DEBUG_DUMP_CONFIG must redact Reality.ShortID",
    )
    check_contains(
        findings,
        "hscontrol/app.go",
        "cfgCopy.XRay.Reality.DecoyProxy = xray.RedactProxyURL(",
        "STEALTHSCALE_DEBUG_DUMP_CONFIG must redact Reality.DecoyProxy credentials",
    )
    check_contains(
        findings,
        "hscontrol/app.go",
        "cfgCopy.OIDC.ProxyURL = xray.RedactProxyURL(",
        "STEALTHSCALE_DEBUG_DUMP_CONFIG must redact OIDC.ProxyURL credentials",
    )

    # 19. Reality exit/DNS tunnels must enable Vision padding/chaff framing.
    check_contains(
        findings,
        "hscontrol/xray/proxy.go",
        "vlessAddonVisionTCP",
        "VLESS exit proxy must use Vision padding/chaff framing on Reality streams",
    )

    if findings:
        print("STEALTH AUDIT FAILED:", file=sys.stderr)
        for f in findings:
            print(f"  - {f}", file=sys.stderr)
        return 1

    print("stealth_audit.py: all 19 static attack-surface checks passed.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
