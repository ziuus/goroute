#!/usr/bin/env bash
set -euo pipefail

# GoRoute 1-Line Installer
# Usage: curl -fsSL https://raw.githubusercontent.com/ziuus/goroute/main/install.sh | bash

REPO="ziuus/goroute"
INSTALL_DIR="${HOME}/.local/bin"
BINARY_NAME="goroute"

echo "⚡ Installing GoRoute - High-Performance Multi-Provider LLM Gateway..."

# Detect OS & Architecture
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "$ARCH" in
    x86_64|amd64) ARCH="x86_64" ;;
    arm64|aarch64) ARCH="arm64" ;;
    *)
        echo "❌ Unsupported architecture: $ARCH"
        exit 1
        ;;
esac

case "$OS" in
    linux) OS="Linux" ;;
    darwin) OS="Darwin" ;;
    *)
        echo "❌ Unsupported operating system: $OS"
        exit 1
        ;;
esac

mkdir -p "$INSTALL_DIR"
DESTINATION="${INSTALL_DIR}/${BINARY_NAME}"
if [ -d "$DESTINATION" ]; then
    echo "❌ Cannot install GoRoute: $DESTINATION is a directory." >&2
    exit 1
fi

# Stage next to the destination so replacement only happens once a new binary
# is ready, without changing any existing install after a failed upgrade.
TMP_DIR=$(mktemp -d "${INSTALL_DIR}/.goroute-install.XXXXXX")
trap 'rm -rf "$TMP_DIR"' EXIT
STAGED_BINARY="${TMP_DIR}/${BINARY_NAME}"
READY=false

if command -v go >/dev/null 2>&1; then
    echo "📦 Go toolchain detected. Compiling latest GoRoute binary..."
    if GOBIN="$TMP_DIR" go install "github.com/${REPO}/cmd/goroute@latest" &&
        [ -f "$STAGED_BINARY" ] && [ -x "$STAGED_BINARY" ] && [ ! -L "$STAGED_BINARY" ]; then
        READY=true
    else
        rm -f "$STAGED_BINARY"
    fi
fi

if [ "$READY" = false ]; then
    echo "🌐 Downloading latest pre-compiled binary from GitHub Releases..."
    # GoReleaser names archives with a capitalized OS, including Darwin.
    # Use portable sed instead of GNU-only grep -P (not available on macOS).
    if ! RELEASE_JSON=$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest"); then
        echo "❌ Could not resolve the latest GoRoute release."
        exit 1
    fi
    LATEST_TAG=$(printf '%s\n' "$RELEASE_JSON" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
    if [[ ! "$LATEST_TAG" =~ ^v[0-9][0-9A-Za-z._+-]*$ ]]; then
        echo "❌ Latest release response did not contain a valid release tag."
        exit 1
    fi
    RELEASE_URL="https://github.com/${REPO}/releases/download/${LATEST_TAG}/goroute_${OS}_${ARCH}.tar.gz"

    if curl -sL --fail "$RELEASE_URL" -o "${TMP_DIR}/goroute.tar.gz" &&
        tar -xzf "${TMP_DIR}/goroute.tar.gz" -C "$TMP_DIR" &&
        [ -f "$STAGED_BINARY" ] && [ ! -L "$STAGED_BINARY" ]; then
        chmod +x "$STAGED_BINARY"
        READY=true
    fi
fi

if [ "$READY" = false ]; then
    echo "❌ Installation failed. Please ensure Go is installed or check https://github.com/${REPO}/releases" >&2
    exit 1
fi

mv -f "$STAGED_BINARY" "$DESTINATION"

# Ensure install directory is in PATH
if [[ ":$PATH:" != *":$INSTALL_DIR:"* ]]; then
    echo "ℹ️  Adding $INSTALL_DIR to PATH in shell profile..."
    SHELL_PROFILE="${HOME}/.bashrc"
    if [ -f "${HOME}/.zshrc" ]; then
        SHELL_PROFILE="${HOME}/.zshrc"
    fi
    echo "export PATH=\"\$PATH:${INSTALL_DIR}\"" >> "$SHELL_PROFILE"
fi

echo ""
echo "🎉 GoRoute successfully installed to: ${INSTALL_DIR}/${BINARY_NAME}"
echo ""
echo "Next steps:"
echo "  1. Authenticate Antigravity (or other providers):"
echo "     goroute auth login antigravity"
echo ""
echo "  2. Configure your coding agents in 1 click:"
echo "     goroute setup all"
echo ""
echo "  3. Start the gateway:"
echo "     goroute serve"
echo "     (or enable background service: goroute autostart enable)"
echo ""
