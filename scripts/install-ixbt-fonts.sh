#!/bin/sh
set -eu

SRC_DIR="${1:-fonts/ixbt}"
DEST_DIR="${2:-/usr/local/share/fonts/ixbt}"

if [ ! -d "$SRC_DIR" ]; then
  echo "FAIL: source font directory not found: $SRC_DIR" >&2
  exit 1
fi

if ! command -v fc-cache >/dev/null 2>&1; then
  echo "FAIL: fc-cache not found; install fontconfig first" >&2
  exit 1
fi

mkdir -p "$DEST_DIR" /var/cache/fontconfig
chmod 0777 /var/cache/fontconfig
cp "$SRC_DIR"/text-preview-*.ttf "$SRC_DIR"/text-preview-fonts-OFL.txt "$DEST_DIR"/
chmod 0755 "$DEST_DIR"
chmod 0644 "$DEST_DIR"/text-preview-*.ttf "$DEST_DIR"/text-preview-fonts-OFL.txt
FONTCONFIG_PATH="${FONTCONFIG_PATH:-/etc/fonts}" fc-cache -f
