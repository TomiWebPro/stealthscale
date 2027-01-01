#!/usr/bin/env bash
# StealthScale friendly installer (Linux & macOS)
#
# Guides a non-technical user through:
#   1) Joining an existing network by pasting a Magic String (runs `stscale join`)
#   2) Setting up their own StealthScale server + WebUI
#
# Usage:
#   ./scripts/install.sh                         # interactive wizard
#   ./scripts/install.sh --join                  # install and launch `stscale join`
#   ./scripts/install.sh --binary ./stscale      # use a prebuilt binary
#   ./scripts/install.sh --release-url <url>     # download binary from URL

set -euo pipefail

BIN_SRC=""
RELEASE_URL="${STEALTHSCALE_RELEASE_URL:-}"
MODE=""
INSTALL_DIR="${STEALTHSCALE_INSTALL_DIR:-}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --join)
      MODE="join"
      shift
      ;;
    --server)
      MODE="server"
      shift
      ;;
    --binary)
      BIN_SRC="${2:-}"
      shift 2
      ;;
    --release-url)
      RELEASE_URL="${2:-}"
      shift 2
      ;;
    --install-dir)
      INSTALL_DIR="${2:-}"
      shift 2
      ;;
    -h|--help)
      echo "Usage: $0 [--join | --server] [--binary PATH] [--release-url URL] [--install-dir DIR]"
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1
      ;;
  esac
done

echo ""
echo "============================================"
echo "  Welcome to StealthScale Setup"
echo "============================================"
echo ""

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
esac
echo "[*] Detected system: ${OS}/${ARCH}"

if [[ -z "$INSTALL_DIR" ]]; then
  if [[ -w "/usr/local/bin" ]]; then
    INSTALL_DIR="/usr/local/bin"
  else
    INSTALL_DIR="$HOME/.local/bin"
  fi
fi
mkdir -p "$INSTALL_DIR"
BIN_DST="${INSTALL_DIR}/stscale"

# Obtain the stscale binary
if [[ -n "$BIN_SRC" ]]; then
  if [[ ! -f "$BIN_SRC" ]]; then
    echo "[!] Binary not found: $BIN_SRC" >&2
    exit 1
  fi
  echo "[*] Installing binary from $BIN_SRC -> $BIN_DST"
  install -m 0755 "$BIN_SRC" "$BIN_DST"
elif [[ -f "./stscale" ]]; then
  echo "[*] Found local ./stscale — installing -> $BIN_DST"
  install -m 0755 "./stscale" "$BIN_DST"
elif command -v stscale >/dev/null 2>&1; then
  BIN_DST="$(command -v stscale)"
  echo "[*] Using already-installed stscale at $BIN_DST"
elif [[ -n "$RELEASE_URL" ]]; then
  echo "[*] Downloading stscale from $RELEASE_URL"
  tmp_bin="$(mktemp)"
  trap 'rm -f "$tmp_bin"' EXIT
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$RELEASE_URL" -o "$tmp_bin"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$tmp_bin" "$RELEASE_URL"
  else
    echo "[!] Please install curl or wget, or pass --binary /path/to/stscale" >&2
    exit 1
  fi
  install -m 0755 "$tmp_bin" "$BIN_DST"
elif [[ -f "./go.mod" ]] && command -v go >/dev/null 2>&1; then
  echo "[*] Building stscale from source (this may take a minute)..."
  go build -o "$BIN_DST" ./cmd/stealthscale
else
  echo "[!] Could not find a stscale binary to install." >&2
  echo "    - If you downloaded a release, run: $0 --binary ./stscale" >&2
  echo "    - Or install from source with Go:   go build -o stscale ./cmd/stealthscale && $0 --binary ./stscale" >&2
  exit 1
fi

case ":$PATH:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    echo "[!] Note: ${INSTALL_DIR} is not in your PATH yet."
    echo "    Add this to your shell profile: export PATH=\"${INSTALL_DIR}:\$PATH\""
    ;;
esac

if [[ -z "$MODE" ]]; then
  echo ""
  echo "What would you like to do?"
  echo "  1) Join an existing network (paste a Magic String invite)  [easiest]"
  echo "  2) Set up your own server (control plane + WebUI)"
  echo ""
  read -r -p "Choose [1/2] (default 1): " choice
  case "${choice:-1}" in
    2) MODE="server" ;;
    *) MODE="join" ;;
  esac
fi

if [[ "$MODE" == "join" ]]; then
  echo ""
  echo "[*] Ready to join! Paste your Magic String when prompted."
  echo "    Tip: you can reconnect anytime later by running: stscale join"
  echo ""
  exec "$BIN_DST" join
fi

# Server setup mode
if [[ "$OS" == "darwin" ]]; then
  CFG_DIR="/usr/local/etc/stealthscale"
  [[ -w "/usr/local/etc" ]] || CFG_DIR="$HOME/.stealthscale"
else
  CFG_DIR="/etc/stealthscale"
  [[ -w "/etc" ]] || CFG_DIR="$HOME/.stealthscale"
fi
mkdir -p "$CFG_DIR"
CFG_DST="${CFG_DIR}/config.yaml"

if [[ -f "$CFG_DST" ]]; then
  echo "[*] Keeping existing config at $CFG_DST"
elif [[ -f "./config-example.yaml" ]]; then
  cp "./config-example.yaml" "$CFG_DST"
  chmod 0600 "$CFG_DST" || true
  echo "[*] Created starter config at $CFG_DST"
else
  echo "[*] No config-example.yaml found — configure $CFG_DST before running in production."
fi

echo ""
echo "============================================"
echo "  Server Setup Complete!"
echo "============================================"
echo ""
echo "  1) Start the server:"
echo "       ${BIN_DST} serve --config ${CFG_DST}"
echo ""
echo "  2) Open the friendly WebUI in your browser:"
echo "       http://127.0.0.1:8080/web"
echo ""
echo "  3) Inside the WebUI:"
echo "       - Create your admin login"
echo "       - Go to 'Get started' to generate a Magic String invite"
echo "       - Check 'Decoy strategy' (Cloudflare is recommended by default)"
echo "       - Check 'DERP relays' for the live relay map"
echo ""
echo "  To connect another device, have them run: stscale join"
echo ""
