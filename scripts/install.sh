#!/bin/sh
# StealthScale one-liner installer (Linux & macOS, POSIX sh)
#
# Installs both `stealthscale` and the `stscale` alias, shows your current
# system state right away, and opens the friendly interactive dashboard.
#
# Quick install (one-liner):
#   curl -fsSL https://raw.githubusercontent.com/TomiWebPro/stealthscale/main/scripts/install.sh | sh
#
# Options (when run directly or with `sh -s -- ...`):
#   --join              Open the Magic String join wizard after install
#   --server            Create a starter server config and print next steps
#   --no-launch         Install and show system state, do not open dashboard
#   --binary PATH       Install from a prebuilt local binary
#   --release-url URL   Download binary directly from URL
#   --version TAG       Install a specific GitHub release tag (e.g. v0.1.0)
#   --ref REF           Git branch/tag to build from when no release exists (default: main)
#   --install-dir DIR   Target directory (default: /usr/local/bin if writable, else ~/.local/bin)
#   --no-path-edit      Do not modify shell profile files when adding PATH entry

set -eu

REPO="TomiWebPro/stealthscale"
REPO_URL="https://github.com/${REPO}.git"

BIN_SRC=""
RELEASE_URL="${STEALTHSCALE_RELEASE_URL:-}"
VERSION="${STEALTHSCALE_VERSION:-}"
GIT_REF="${STEALTHSCALE_REF:-main}"
MODE="${STEALTHSCALE_MODE:-}"
INSTALL_DIR="${STEALTHSCALE_INSTALL_DIR:-}"
NO_LAUNCH="${STEALTHSCALE_NO_LAUNCH:-0}"
NO_PATH_EDIT="${STEALTHSCALE_NO_PATH_EDIT:-0}"
TMP_DIR=""

cleanup() {
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT INT TERM

usage() {
  cat <<'EOF'
Usage: install.sh [options]

Options:
  --join              Install and jump straight into 'stealthscale join'
  --server            Install starter config and show server setup steps
  --no-launch         Install and show system state without opening the menu
  --binary PATH       Use a local prebuilt binary
  --release-url URL   Download binary from a direct URL
  --version TAG       Download a specific GitHub release tag
  --ref REF           Git branch/tag to build from source (default: main)
  --install-dir DIR   Install directory (default: /usr/local/bin or ~/.local/bin)
  --no-path-edit      Do not append PATH export to shell profiles
  -h, --help          Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --join)
      MODE="join"
      shift
      ;;
    --server)
      MODE="server"
      shift
      ;;
    --no-launch)
      NO_LAUNCH="1"
      shift
      ;;
    --binary)
      [ $# -ge 2 ] || { echo "[!] --binary requires a path" >&2; exit 1; }
      BIN_SRC="$2"
      shift 2
      ;;
    --release-url)
      [ $# -ge 2 ] || { echo "[!] --release-url requires a URL" >&2; exit 1; }
      RELEASE_URL="$2"
      shift 2
      ;;
    --version)
      [ $# -ge 2 ] || { echo "[!] --version requires a tag" >&2; exit 1; }
      VERSION="$2"
      shift 2
      ;;
    --ref)
      [ $# -ge 2 ] || { echo "[!] --ref requires a branch or tag" >&2; exit 1; }
      GIT_REF="$2"
      shift 2
      ;;
    --install-dir)
      [ $# -ge 2 ] || { echo "[!] --install-dir requires a directory" >&2; exit 1; }
      INSTALL_DIR="$2"
      shift 2
      ;;
    --no-path-edit)
      NO_PATH_EDIT="1"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "[!] Unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

download_file() {
  url="$1"
  out="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$out"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$out" "$url"
  else
    return 127
  fi
}

fetch_text() {
  url="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO- "$url"
  else
    return 127
  fi
}

sha256_file() {
  file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print $1}'
  else
    return 1
  fi
}

install_binary() {
  src="$1"
  dst_dir="$2"
  primary="${dst_dir}/stealthscale"
  alias_bin="${dst_dir}/stscale"

  mkdir -p "$dst_dir"
  if command -v install >/dev/null 2>&1; then
    install -m 0755 "$src" "$primary"
  else
    cp "$src" "$primary"
    chmod 0755 "$primary"
  fi
  rm -f "$alias_bin"
  ln -s "$primary" "$alias_bin" 2>/dev/null || cp "$primary" "$alias_bin"
  chmod 0755 "$alias_bin" 2>/dev/null || true
}

ensure_path() {
  dir="$1"
  case ":$PATH:" in
    *":${dir}:"*)
      return 0
      ;;
  esac

  export_line="export PATH=\"${dir}:\$PATH\""
  added=0
  if [ "$NO_PATH_EDIT" != "1" ]; then
    for profile in "$HOME/.profile" "$HOME/.bashrc" "$HOME/.zshrc"; do
      if [ "$profile" = "$HOME/.profile" ] || [ -f "$profile" ]; then
        if [ -f "$profile" ] && grep -F "$dir" "$profile" >/dev/null 2>&1; then
          added=1
          continue
        fi
        printf '\n# Added by StealthScale installer\n%s\n' "$export_line" >> "$profile" 2>/dev/null && added=1 || true
      fi
    done
  fi

  PATH="${dir}:${PATH}"
  export PATH

  echo "[!] Note: ${dir} was not yet in your PATH."
  if [ "$added" -eq 1 ]; then
    echo "    Added it to your shell profile — open a new terminal (or run):"
  else
    echo "    Add it to your shell profile with:"
  fi
  echo "      ${export_line}"
}

try_github_release() {
  os="$1"
  arch="$2"
  out_bin="$3"
  out_dir="$4"

  if [ -n "$VERSION" ]; then
    api_url="https://api.github.com/repos/${REPO}/releases/tags/${VERSION}"
    meta="$(fetch_text "$api_url" 2>/dev/null || true)"
  else
    meta="$(fetch_text "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null || true)"
    if ! printf '%s\n' "$meta" | grep -q "browser_download_url"; then
      # Fall back to newest published release (includes prereleases like alpha)
      meta="$(fetch_text "https://api.github.com/repos/${REPO}/releases?per_page=5" 2>/dev/null || true)"
    fi
  fi
  if [ -z "$meta" ]; then
    return 1
  fi

  # Extract matching browser_download_url for stealthscale_<ver>_<os>_<arch>
  asset_url="$(printf '%s\n' "$meta" | grep -oE "https://github.com/${REPO}/releases/download/[^\"]+_${os}_${arch}" | head -n 1 || true)"
  if [ -z "$asset_url" ]; then
    return 1
  fi

  # Match checksums.txt from the exact same release tag as the selected asset.
  release_base="${asset_url%/*}"
  asset_name="$(basename "$asset_url")"
  echo "[*] Downloading release binary ${asset_name}..."
  if ! download_file "$asset_url" "$out_bin"; then
    return 1
  fi

  checksums_url="${release_base}/checksums.txt"
  if [ -n "$checksums_url" ]; then
    checksums_file="${out_dir}/checksums.txt"
    if download_file "$checksums_url" "$checksums_file" 2>/dev/null; then
      expected="$(grep -F "  ${asset_name}" "$checksums_file" | awk '{print $1}' | head -n 1 || true)"
      if [ -z "$expected" ]; then
        expected="$(grep -F " ${asset_name}" "$checksums_file" | awk '{print $1}' | head -n 1 || true)"
      fi
      if [ -n "$expected" ]; then
        actual="$(sha256_file "$out_bin" 2>/dev/null || true)"
        if [ -n "$actual" ]; then
          if [ "$actual" != "$expected" ]; then
            echo "[!] Checksum mismatch for ${asset_name} (expected ${expected}, got ${actual})" >&2
            return 2
          fi
          echo "[*] Verified SHA-256 checksum."
        fi
      fi
    fi
  fi
  return 0
}

echo ""
echo "============================================"
echo "  Welcome to StealthScale Setup"
echo "============================================"
echo ""

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
  linux|darwin|freebsd) ;;
  *)
    echo "[!] Unsupported OS: ${OS} (on Windows, use scripts/install.ps1)" >&2
    exit 1
    ;;
esac

RAW_ARCH="$(uname -m)"
case "$RAW_ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  armv6l) ARCH="armv6" ;;
  armv7l) ARCH="armv7" ;;
  *) ARCH="$RAW_ARCH" ;;
esac
echo "[*] Detected system: ${OS}/${ARCH}"

if [ -z "$INSTALL_DIR" ]; then
  if [ -d "/usr/local/bin" ] && [ -w "/usr/local/bin" ]; then
    INSTALL_DIR="/usr/local/bin"
  else
    INSTALL_DIR="${HOME}/.local/bin"
  fi
fi

TMP_DIR="$(mktemp -d)"
BUILT_BIN="${TMP_DIR}/stealthscale"
READY_BIN=""

if [ -n "$BIN_SRC" ]; then
  if [ ! -f "$BIN_SRC" ]; then
    echo "[!] Binary not found: ${BIN_SRC}" >&2
    exit 1
  fi
  echo "[*] Installing binary from ${BIN_SRC}..."
  READY_BIN="$BIN_SRC"
elif [ -n "$RELEASE_URL" ]; then
  echo "[*] Downloading StealthScale from ${RELEASE_URL}..."
  if ! download_file "$RELEASE_URL" "$BUILT_BIN"; then
    echo "[!] Download failed. Install curl/wget or pass --binary /path/to/stealthscale" >&2
    exit 1
  fi
  READY_BIN="$BUILT_BIN"
elif [ -f "./go.mod" ] && command -v go >/dev/null 2>&1; then
  echo "[*] Building StealthScale from this folder (uses Go build cache)..."
  go build -o "$BUILT_BIN" ./cmd/stealthscale
  READY_BIN="$BUILT_BIN"
elif [ -f "./stealthscale" ] && [ -x "./stealthscale" ]; then
  echo "[*] Found local ./stealthscale — installing..."
  READY_BIN="./stealthscale"
elif [ -f "./stscale" ] && [ -x "./stscale" ]; then
  echo "[*] Found local ./stscale — installing..."
  READY_BIN="./stscale"
elif try_github_release "$OS" "$ARCH" "$BUILT_BIN" "$TMP_DIR"; then
  READY_BIN="$BUILT_BIN"
else
  rc=$?
  if [ "$rc" -eq 2 ]; then
    exit 1
  fi
  if command -v go >/dev/null 2>&1 && command -v git >/dev/null 2>&1; then
    echo "[*] No prebuilt release found yet — building from source (${GIT_REF})..."
    echo "    This usually takes 1-2 minutes the first time."
    git clone --depth 1 --branch "$GIT_REF" "$REPO_URL" "${TMP_DIR}/src"
    (cd "${TMP_DIR}/src" && go build -o "$BUILT_BIN" ./cmd/stealthscale)
    READY_BIN="$BUILT_BIN"
  else
    echo "" >&2
    echo "[!] Could not install StealthScale automatically." >&2
    echo "    No prebuilt release was found for ${OS}/${ARCH}, and Go/git are not installed." >&2
    echo "" >&2
    echo "    Options:" >&2
    echo "      1) Install Go 1.26+ and git, then re-run this installer" >&2
    echo "      2) Download a release binary and run: $0 --binary ./stealthscale" >&2
    exit 1
  fi
fi

install_binary "$READY_BIN" "$INSTALL_DIR"
BIN_DST="${INSTALL_DIR}/stealthscale"
echo "[*] Installed: ${BIN_DST} (plus short alias: ${INSTALL_DIR}/stscale)"
ensure_path "$INSTALL_DIR"

echo ""
echo "============================================"
echo "  Current System State"
echo "============================================"
echo ""
"$BIN_DST" peers || true

if [ "$MODE" = "server" ]; then
  if [ "$OS" = "darwin" ]; then
    CFG_DIR="/usr/local/etc/stealthscale"
    [ -w "/usr/local/etc" ] || CFG_DIR="${HOME}/.stealthscale"
  else
    CFG_DIR="/etc/stealthscale"
    [ -w "/etc" ] || CFG_DIR="${HOME}/.stealthscale"
  fi
  mkdir -p "$CFG_DIR"
  CFG_DST="${CFG_DIR}/config.yaml"

  if [ -f "$CFG_DST" ]; then
    echo "[*] Keeping existing config at ${CFG_DST}"
  elif [ -f "./config-example.yaml" ]; then
    cp "./config-example.yaml" "$CFG_DST"
    chmod 0600 "$CFG_DST" 2>/dev/null || true
    echo "[*] Created starter config at ${CFG_DST}"
  fi

  echo ""
  echo "  Server quick start:"
  echo "    1) Start server:   stealthscale serve --config ${CFG_DST}"
  echo "    2) Open WebUI:     http://127.0.0.1:8080/web"
  echo "    3) Invite friends: stealthscale invite   (creates a Magic String)"
  echo ""
  exit 0
fi

echo ""
echo "============================================"
echo "  All Set!"
echo "============================================"
echo ""
echo "  Anytime you want the interactive menu or status, just run:"
echo "    stealthscale"
echo ""
echo "  Useful shortcuts:"
echo "    stealthscale join      Join a network with a Magic String"
echo "    stealthscale peers     See devices & how to connect"
echo "    stealthscale invite    Create a Magic String for someone else"
echo ""

if [ "$NO_LAUNCH" = "1" ]; then
  exit 0
fi

# Support interactive prompts even when piped through `curl ... | sh`
if [ -r /dev/tty ] && [ -w /dev/tty ]; then
  if [ "$MODE" = "join" ]; then
    exec "$BIN_DST" join </dev/tty >/dev/tty
  fi
  printf "Open the interactive dashboard now? [Y/n]: " >/dev/tty
  IFS= read -r answer </dev/tty || answer="n"
  case "$answer" in
    n|N|no|NO)
      exit 0
      ;;
    *)
      exec "$BIN_DST" </dev/tty >/dev/tty
      ;;
  esac
fi
