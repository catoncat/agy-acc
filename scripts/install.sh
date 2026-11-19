#!/usr/bin/env bash
set -euo pipefail

REPO_URL="${AGY_ACC_REPO:-https://github.com/catoncat/agy-acc.git}"
BINDIR="${AGY_ACC_BIN_DIR:-$HOME/.local/bin}"
INSTALL_SERVICE="${AGY_ACC_INSTALL_SERVICE:-1}"

if ! command -v go >/dev/null 2>&1; then
  echo "Error: Go (1.25+) is required to build agy-acc. Install via 'brew install go'." >&2
  exit 1
fi

SCRIPT_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
  SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fi

if [ -n "$SCRIPT_DIR" ] && [ -f "$SCRIPT_DIR/go.mod" ]; then
  SRC_DIR="$SCRIPT_DIR"
  CLEANUP_TMP=""
else
  TMP_DIR="$(mktemp -d)"
  CLEANUP_TMP="$TMP_DIR"
  trap 'rm -rf "$CLEANUP_TMP"' EXIT
  echo "Cloning $REPO_URL..."
  git clone --depth 1 "$REPO_URL" "$TMP_DIR/agy-acc"
  SRC_DIR="$TMP_DIR/agy-acc"
fi

echo "Building agy-acc..."
mkdir -p "$BINDIR"
COMMIT="$(git -C "$SRC_DIR" rev-parse --short HEAD 2>/dev/null || echo dev)"
(cd "$SRC_DIR" && go build -ldflags "-s -w -X main.gitCommit=$COMMIT" -o "$BINDIR/agy-acc" .)
chmod 0755 "$BINDIR/agy-acc"
echo "Installed: $BINDIR/agy-acc"

if [ "$(uname -s)" = "Darwin" ] && [ "$INSTALL_SERVICE" = "1" ]; then
  "$BINDIR/agy-acc" service install
fi

"$BINDIR/agy-acc" doctor || true
echo ""
echo "Next steps:"
echo "  1. Capture your existing Antigravity CLI login:  agy-acc capture"
echo "  2. Add another isolated account slot:            agy-acc add"
echo "  3. Launch accounts concurrently:                 agy  |  agy2  |  agy3"
