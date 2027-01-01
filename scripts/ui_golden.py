#!/usr/bin/env python3
"""Deterministic headless-browser PNG golden SHA-256 test for StealthScale WebUI.

Renders canonical fake-UI states from tools/ui-preview to temporary PNGs,
computes their SHA-256 digests, and verifies exact reproduction without ever
committing or uploading raw PNG screenshots.

Modes:
  python3 scripts/ui_golden.py --self-check-repro --write-manifest ui_golden_sha256.txt
      Renders every view twice in isolated browser profiles and asserts the
      two runs produce identical SHA-256 digests. Writes ONLY the SHA-256 text
      manifest (no PNG images).

  python3 scripts/ui_golden.py --verify [--manifest hscontrol/webui/testdata/ui_golden.sha256]
      Renders every view and fails non-zero if any SHA-256 differs from the
      committed manifest.

  python3 scripts/ui_golden.py --update [--manifest hscontrol/webui/testdata/ui_golden.sha256]
      Regenerates the committed SHA-256 manifest from the current UI render.
"""

from __future__ import annotations

import argparse
import hashlib
import os
import pathlib
import platform
import shutil
import socket
import subprocess
import sys
import tempfile
import time

ROOT = pathlib.Path(__file__).resolve().parent.parent
DEFAULT_MANIFEST = ROOT / "hscontrol" / "webui" / "testdata" / "ui_golden.sha256"

# Canonical fake-UI views rendered to PNG (filename, URL path + query + hash).
VIEWS: list[tuple[str, str]] = [
    ("onboarding-obsidian.png", "/web/?golden=1&theme=obsidian#onboarding"),
    ("decoy-obsidian.png", "/web/?golden=1&theme=obsidian#decoy"),
    ("derp-aurora.png", "/web/?golden=1&theme=aurora#derp"),
    ("nodes-obsidian.png", "/web/?golden=1&theme=obsidian#nodes"),
    ("nodes-paper.png", "/web/?golden=1&theme=paper#nodes"),
    ("auth-obsidian.png", "/web/auth.html?golden=1&theme=obsidian"),
]


def find_browser(explicit: str = "") -> str:
    if explicit:
        return explicit
    candidates = [
        "google-chrome",
        "chromium",
        "chromium-browser",
        "chrome",
        r"C:\Program Files\Google\Chrome\Application\chrome.exe",
        r"C:\Program Files (x86)\Google\Chrome\Application\chrome.exe",
        r"C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe",
        r"C:\Program Files\Microsoft\Edge\Application\msedge.exe",
        "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    ]
    for c in candidates:
        if os.path.isabs(c) and os.path.exists(c):
            return c
        found = shutil.which(c)
        if found:
            return found
    raise FileNotFoundError(
        "No Chrome/Chromium/Edge binary found for golden PNG rendering. "
        "Pass --browser /path/to/chrome."
    )


def pick_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def wait_for_port(host: str, port: int, timeout: float = 15.0) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with socket.create_connection((host, port), timeout=0.5):
                return
        except OSError:
            time.sleep(0.1)
    raise TimeoutError(f"Timed out waiting for preview server at {host}:{port}")


def sha256_file(path: pathlib.Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def render_view(browser: str, base_url: str, path: str, out_png: pathlib.Path, profile_dir: pathlib.Path) -> str:
    url = base_url.rstrip("/") + path
    cmd = [
        browser,
        "--headless=new",
        "--no-sandbox",
        "--disable-gpu",
        "--disable-gpu-sandbox",
        "--disable-gpu-vsync",
        "--disable-software-rasterizer=false",
        "--force-color-profile=srgb",
        "--disable-font-subpixel-positioning",
        "--font-render-hinting=none",
        "--disable-dev-shm-usage",
        "--disable-extensions",
        "--disable-background-networking",
        "--disable-sync",
        "--no-first-run",
        "--hide-scrollbars",
        "--force-device-scale-factor=1",
        "--window-size=1280,800",
        "--virtual-time-budget=4000",
        "--run-all-compositor-stages-before-draw",
        f"--user-data-dir={profile_dir}",
        f"--screenshot={out_png}",
        url,
    ]
    res = subprocess.run(cmd, capture_output=True, text=True, timeout=45)
    if res.returncode != 0 or not out_png.exists() or out_png.stat().st_size == 0:
        raise RuntimeError(
            f"Headless render failed for {path} (exit {res.returncode}): "
            f"{(res.stderr or res.stdout).strip()[:400]}"
        )
    return sha256_file(out_png)


def render_all(browser: str, base_url: str, out_dir: pathlib.Path) -> dict[str, str]:
    out_dir.mkdir(parents=True, exist_ok=True)
    hashes: dict[str, str] = {}
    with tempfile.TemporaryDirectory(prefix="stscale-ui-prof-") as prof:
        prof_path = pathlib.Path(prof)
        for name, route in VIEWS:
            target = out_dir / name
            # Fresh subdirectory per view keeps localStorage/theme completely isolated.
            view_prof = prof_path / name.replace(".png", "")
            view_prof.mkdir(parents=True, exist_ok=True)
            digest = render_view(browser, base_url, route, target, view_prof)
            hashes[name] = digest
    return hashes


def write_manifest(path: pathlib.Path, hashes: dict[str, str]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    lines = [
        f"# StealthScale UI Golden SHA-256 manifest (platform={platform.system().lower()}-{platform.machine().lower()})",
        "# PNG screenshots are NEVER committed or uploaded — CI reproduces them and verifies these SHA-256 digests.",
    ]
    for name in sorted(hashes):
        lines.append(f"{hashes[name]}  {name}")
    path.write_text("\n".join(lines) + "\n", encoding="utf-8")


def read_manifest(path: pathlib.Path) -> dict[str, str]:
    if not path.exists():
        raise FileNotFoundError(f"Golden manifest not found: {path}")
    out: dict[str, str] = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        s = line.strip()
        if not s or s.startswith("#"):
            continue
        parts = s.split()
        if len(parts) != 2:
            raise ValueError(f"Malformed manifest line: {line!r}")
        out[parts[1]] = parts[0].lower()
    return out


def compare_hashes(label: str, expected: dict[str, str], actual: dict[str, str]) -> list[str]:
    errs: list[str] = []
    for name, exp_hash in sorted(expected.items()):
        got = actual.get(name)
        if got is None:
            errs.append(f"{label}: missing render for {name}")
        elif got != exp_hash:
            errs.append(f"{label}: SHA-256 mismatch for {name}: expected {exp_hash}, got {got}")
    for name in sorted(actual):
        if name not in expected:
            errs.append(f"{label}: unexpected extra render {name}")
    return errs


def main() -> int:
    ap = argparse.ArgumentParser(description="Deterministic WebUI PNG golden SHA-256 verification")
    ap.add_argument("--browser", default="", help="Path to Chrome/Chromium/Edge binary")
    ap.add_argument("--url", default="", help="Existing preview server URL (otherwise starts tools/ui-preview)")
    ap.add_argument("--manifest", default=str(DEFAULT_MANIFEST), help="Committed SHA-256 manifest path")
    ap.add_argument("--write-manifest", default="", help="Write SHA-256 manifest of this run (no PNGs!)")
    ap.add_argument("--keep-dir", default="", help="Optional temp dir to keep rendered PNGs for local inspection")
    ap.add_argument("--update", action="store_true", help="Update the committed SHA-256 manifest")
    ap.add_argument("--verify", action="store_true", help="Verify against the committed SHA-256 manifest")
    ap.add_argument("--self-check-repro", action="store_true", help="Render twice and require identical SHA-256 digests")
    args = ap.parse_args()

    browser = find_browser(args.browser)
    print(f"ui_golden.py: using browser {browser}")

    server_proc: subprocess.Popen[str] | None = None
    tmp_bin_dir: tempfile.TemporaryDirectory[str] | None = None
    base_url = args.url

    try:
        if not base_url:
            port = pick_free_port()
            addr = f"127.0.0.1:{port}"
            base_url = f"http://{addr}"
            tmp_bin_dir = tempfile.TemporaryDirectory(prefix="stscale-ui-bin-")
            bin_name = "ui-preview.exe" if os.name == "nt" else "ui-preview"
            bin_path = pathlib.Path(tmp_bin_dir.name) / bin_name
            print("ui_golden.py: building deterministic fake-UI preview server...")
            build = subprocess.run(
                ["go", "build", "-o", str(bin_path), "./tools/ui-preview"],
                cwd=ROOT,
                capture_output=True,
                text=True,
            )
            if build.returncode != 0:
                print(build.stderr or build.stdout, file=sys.stderr)
                return 1
            server_proc = subprocess.Popen(
                [str(bin_path), "-addr", addr],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                text=True,
            )
            wait_for_port("127.0.0.1", port)

        with tempfile.TemporaryDirectory(prefix="stscale-ui-out-") as out_tmp:
            run1_dir = pathlib.Path(args.keep_dir) if args.keep_dir else (pathlib.Path(out_tmp) / "run1")
            hashes1 = render_all(browser, base_url, run1_dir)
            print("ui_golden.py: rendered SHA-256 digests (PNGs stay local/ephemeral):")
            for name, digest in sorted(hashes1.items()):
                print(f"  {digest}  {name}")

            if args.self_check_repro:
                run2_dir = pathlib.Path(out_tmp) / "run2"
                hashes2 = render_all(browser, base_url, run2_dir)
                errs = compare_hashes("repro", hashes1, hashes2)
                if errs:
                    print("UI GOLDEN REPRODUCTION FAILED:", file=sys.stderr)
                    for e in errs:
                        print(f"  - {e}", file=sys.stderr)
                    return 1
                print("ui_golden.py: 2x render reproduction PASSED (byte-for-byte identical SHA-256).")

            if args.write_manifest:
                write_manifest(pathlib.Path(args.write_manifest), hashes1)
                print(f"ui_golden.py: wrote SHA-256 manifest to {args.write_manifest} (zero PNGs uploaded).")

            manifest_path = pathlib.Path(args.manifest)
            if args.update:
                write_manifest(manifest_path, hashes1)
                print(f"ui_golden.py: updated golden SHA-256 manifest at {manifest_path}")
                return 0

            if args.verify or (not args.self_check_repro and not args.write_manifest):
                expected = read_manifest(manifest_path)
                errs = compare_hashes("manifest", expected, hashes1)
                if errs:
                    print("UI GOLDEN VERIFICATION FAILED:", file=sys.stderr)
                    for e in errs:
                        print(f"  - {e}", file=sys.stderr)
                    return 1
                print(f"ui_golden.py: all {len(hashes1)} PNG SHA-256 digests matched {manifest_path}.")

        return 0
    finally:
        if server_proc is not None:
            server_proc.terminate()
            try:
                server_proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                server_proc.kill()
        if tmp_bin_dir is not None:
            tmp_bin_dir.cleanup()


if __name__ == "__main__":
    raise SystemExit(main())
