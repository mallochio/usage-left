#!/bin/sh
set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

case "$(uname -s)" in
  Darwin) ;;
  *)
    echo "This installer is for macOS. Build from source instead: go build -o usage-left ." >&2
    exit 1
    ;;
esac

case "$(uname -m)" in
  arm64)  BIN="$SCRIPT_DIR/dist/usage-left-darwin-arm64" ;;
  x86_64) BIN="$SCRIPT_DIR/dist/usage-left-darwin-amd64" ;;
  *)
    echo "Unsupported architecture: $(uname -m)" >&2
    exit 1
    ;;
esac

if [ ! -f "$BIN" ]; then
  echo "Missing binary: $BIN" >&2
  exit 1
fi

DEST_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
mkdir -p "$DEST_DIR"
cp "$BIN" "$DEST_DIR/usage-left"
chmod +x "$DEST_DIR/usage-left"

if command -v xattr >/dev/null 2>&1; then
  xattr -d com.apple.quarantine "$DEST_DIR/usage-left" 2>/dev/null || true
fi

echo "Installed $DEST_DIR/usage-left"
case ":$PATH:" in
  *":$DEST_DIR:"*) ;;
  *) echo "Add $DEST_DIR to your PATH: export PATH=\"$DEST_DIR:\$PATH\"" ;;
esac
