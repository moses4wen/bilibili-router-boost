#!/bin/sh
set -e

REPO="moses4wen/bilibili-router-boost"
VERSION="${VERSION:-latest}"
ENABLE_HTTPS="${ENABLE_HTTPS:-0}"
BIN_PATH="/usr/bin/bilibili-router-boost"
INIT_PATH="/etc/init.d/bilibili-router-boost"
CFG_DIR="/etc/bilibili-router-boost"

detect_arch() {
    case "$(uname -m)" in
        aarch64|arm64) echo "arm64" ;;
        x86_64|amd64)  echo "amd64" ;;
        armv7*|armhf)  echo "armv7" ;;
        mipsel|mipsle) echo "mipsle" ;;
        *)
            echo "Unsupported architecture: $(uname -m)" >&2
            exit 1
            ;;
    esac
}

ARCH="$(detect_arch)"
if [ "$VERSION" = "latest" ]; then
    DL_URL="https://github.com/${REPO}/releases/latest/download/bilibili-router-boost-linux-${ARCH}"
    RAW_BASE="https://raw.githubusercontent.com/${REPO}/main"
else
    DL_URL="https://github.com/${REPO}/releases/download/${VERSION}/bilibili-router-boost-linux-${ARCH}"
    RAW_BASE="https://raw.githubusercontent.com/${REPO}/${VERSION}"
fi

echo "==> Detected architecture: ${ARCH}"
echo "==> Mode: ENABLE_HTTPS=${ENABLE_HTTPS} (0=Zero-CA HTTP-only, 1=Full HTTP+HTTPS)"
echo "==> Downloading binary from ${DL_URL}"
mkdir -p "$CFG_DIR"
curl -fsSL "$DL_URL" -o /tmp/bilibili-router-boost.new
chmod +x /tmp/bilibili-router-boost.new

"$INIT_PATH" stop 2>/dev/null || true
mv /tmp/bilibili-router-boost.new "$BIN_PATH"

echo "==> Installing OpenWrt init script"
curl -fsSL "${RAW_BASE}/deploy/openwrt/bilibili-router-boost.init" -o "$INIT_PATH"
if [ "$ENABLE_HTTPS" = "1" ]; then
    sed -i 's/^ENABLE_HTTPS="0"/ENABLE_HTTPS="1"/' "$INIT_PATH"
fi
chmod +x "$INIT_PATH"

echo "==> Installing uninstall helper"
curl -fsSL "${RAW_BASE}/deploy/openwrt/uninstall.sh" -o "${CFG_DIR}/uninstall.sh"
chmod +x "${CFG_DIR}/uninstall.sh"

"$INIT_PATH" enable
"$INIT_PATH" start

echo ""
echo "================================================================"
if [ "$ENABLE_HTTPS" = "1" ]; then
    echo " Bilibili Router Boost installed in FULL HTTP+HTTPS mode!"
    echo " 1. Add FULL-HTTPS DNS rules to AdGuardHome or dnsmasq:"
    echo "    - AdGuardHome: ${RAW_BASE}/deploy/adguardhome-rules-full-https.txt"
    echo "    - dnsmasq:     ${RAW_BASE}/deploy/dnsmasq-full-https.conf"
    echo " 2. Open dashboard & download Local CA for browser devices:"
    echo "    http://<router-lan-ip>:9888/"
else
    echo " Bilibili Router Boost installed in ZERO-CA (HTTP-only) mode!"
    echo " (No Local CA was generated; port 443 is untouched.)"
    echo " 1. Add ZERO-CA PCDN-block DNS rules to AdGuardHome or dnsmasq:"
    echo "    - AdGuardHome: ${RAW_BASE}/deploy/adguardhome-rules-zero-ca.txt"
    echo "    - dnsmasq:     ${RAW_BASE}/deploy/dnsmasq-zero-ca.conf"
    echo " 2. Open live status dashboard:"
    echo "    http://<router-lan-ip>:9888/"
fi
echo "================================================================"
