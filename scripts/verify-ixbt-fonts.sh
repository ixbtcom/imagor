#!/bin/sh
set -eu

FONT_DIR="/usr/local/share/fonts/ixbt"
IMAGOR_BIN=""
SAVE_DIR=""

usage() {
  echo "Usage: $0 [--imagor BIN] [--save-dir DIR]" >&2
  exit 2
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --imagor)
      [ "$#" -ge 2 ] || usage
      IMAGOR_BIN="$2"
      shift 2
      ;;
    --save-dir)
      [ "$#" -ge 2 ] || usage
      SAVE_DIR="$2"
      shift 2
      ;;
    -h|--help)
      usage
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage
      ;;
  esac
done

run_as_nobody() {
  if [ "$(id -u)" -eq 0 ]; then
    if ! command -v setpriv >/dev/null 2>&1; then
      echo "FAIL: setpriv is required when running as root" >&2
      exit 1
    fi
    exec setpriv --reuid=nobody --regid=nogroup --clear-groups -- \
      env FONTCONFIG_PATH="${FONTCONFIG_PATH:-/etc/fonts}" \
          XDG_CACHE_HOME="${XDG_CACHE_HOME:-/tmp}" \
          LD_LIBRARY_PATH="${LD_LIBRARY_PATH:-}" \
          LD_PRELOAD="${LD_PRELOAD:-}" \
          "$@"
  fi
  exec env FONTCONFIG_PATH="${FONTCONFIG_PATH:-/etc/fonts}" \
           XDG_CACHE_HOME="${XDG_CACHE_HOME:-/tmp}" \
           "$@"
}

as_nobody() {
  ( run_as_nobody "$@" )
}

check_charset_codepoints() {
  font_file="$1"
  charset="$(as_nobody fc-query --format='%{charset}' "$font_file")"
  printf '%s\n' "$charset" | awk '
    function hex2dec(s,    i, c, v, res) {
      res = 0
      s = tolower(s)
      for (i = 1; i <= length(s); i++) {
        c = substr(s, i, 1)
        v = index("0123456789abcdef", c) - 1
        if (v < 0) return -1
        res = res * 16 + v
      }
      return res
    }
    BEGIN {
      # Decimal codepoints (mawk does not support 0x hex literals):
      # Yo, yo, Y-short, y-short, Hard-sign, hard-sign, left/right guillemets
      targets[1025] = "U+0401"
      targets[1105] = "U+0451"
      targets[1049] = "U+0419"
      targets[1081] = "U+0439"
      targets[1066] = "U+042A"
      targets[1098] = "U+044A"
      targets[171] = "U+00AB"
      targets[187] = "U+00BB"
    }
    {
      for (i = 1; i <= NF; i++) {
        tok = $i
        dash = index(tok, "-")
        if (dash > 0) {
          lo = hex2dec(substr(tok, 1, dash - 1))
          hi = hex2dec(substr(tok, dash + 1))
        } else {
          lo = hex2dec(tok)
          hi = lo
        }
        if (lo < 0 || hi < 0) continue
        for (cp in targets) {
          if (cp >= lo && cp <= hi) found[cp] = 1
        }
      }
    }
    END {
      missing = ""
      for (cp in targets) {
        if (!(cp in found)) {
          missing = missing " " targets[cp]
        }
      }
      if (missing != "") {
        print "MISSING:" missing
        exit 1
      }
    }
  '
}

echo "Checking font files and fontconfig resolution (as nobody when root)..."

FC_LIST_OUT="$(as_nobody fc-list --format='%{file}|%{family}|%{style}|%{weight}\n')"
FC_LIST_RU="$(as_nobody fc-list ':lang=ru' --format='%{file}\n')"
echo "$FC_LIST_OUT" | grep -F "$FONT_DIR/" | sort

check_font() {
  expected_file="$FONT_DIR/$1"
  expected_family="$2"
  expected_style="$3"
  fc_query="$4"

  if ! as_nobody test -r "$expected_file"; then
    echo "FAIL: nobody cannot read $expected_file" >&2
    exit 1
  fi

  if ! printf '%s\n' "$FC_LIST_OUT" | grep -F "$expected_file|" | grep -F "$expected_family" | grep -F "$expected_style" >/dev/null; then
    echo "FAIL: fc-list missing $expected_file ($expected_family / $expected_style)" >&2
    exit 1
  fi

  if ! printf '%s\n' "$FC_LIST_RU" | grep -Fx "$expected_file" >/dev/null; then
    echo "FAIL: fc-list ':lang=ru' missing $expected_file" >&2
    exit 1
  fi

  lang_tokens="$(as_nobody fc-query --format='%{lang}' "$expected_file")"
  if ! printf '%s\n' "$lang_tokens" | tr '|' '\n' | grep -Fx 'ru' >/dev/null; then
    echo "FAIL: fc-query lang missing 'ru' in $expected_file" >&2
    exit 1
  fi

  if ! charset_err="$(check_charset_codepoints "$expected_file")"; then
    echo "FAIL: $expected_file charset check failed: $charset_err" >&2
    exit 1
  fi

  matched="$(as_nobody fc-match --format='%{file}|%{family}|%{style}|%{weight}' "$fc_query")"
  matched_file="${matched%%|*}"
  if [ "$matched_file" != "$expected_file" ]; then
    echo "FAIL: fc-match '$fc_query' resolved to '$matched', expected '$expected_file'" >&2
    exit 1
  fi
  echo "OK: $1 (lang=ru, charset Yo/Y-short/Hard-sign/guillemets OK, fc-match '$fc_query' -> $matched)"
}

check_font "text-preview-montserrat-bold.ttf" "Montserrat" "Bold" "Montserrat:weight=bold"
check_font "text-preview-montserrat-semibold.ttf" "Montserrat" "SemiBold" "Montserrat:weight=semibold"
check_font "text-preview-inter-regular.ttf" "Inter" "Regular" "Inter:weight=regular"
check_font "text-preview-inter-semibold.ttf" "Inter" "SemiBold" "Inter:weight=semibold"
check_font "text-preview-jetbrains-mono-semibold.ttf" "JetBrains Mono" "SemiBold" "JetBrains Mono:weight=semibold"

if [ -z "$IMAGOR_BIN" ]; then
  echo "OK: fontconfig and Cyrillic charset checks passed (no --imagor binary provided)"
  exit 0
fi

if [ ! -x "$IMAGOR_BIN" ]; then
  echo "FAIL: imagor binary is not executable: $IMAGOR_BIN" >&2
  exit 1
fi

if ! command -v python3 >/dev/null 2>&1; then
  echo "FAIL: python3 is required for PNG verification with --imagor" >&2
  exit 1
fi

PORT="$(python3 -c '
import socket
s = socket.socket()
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
')"

IMAGOR_LOG="$(mktemp /tmp/imagor-fonts-smoke.XXXXXX.log)"
IMAGOR_PID=""

cleanup() {
  rc=$?
  trap - EXIT
  if [ -n "$IMAGOR_PID" ]; then
    kill "$IMAGOR_PID" 2>/dev/null || true
    i=0
    while [ "$i" -lt 20 ] && kill -0 "$IMAGOR_PID" 2>/dev/null; do
      sleep 0.1
      i=$((i + 1))
    done
    if kill -0 "$IMAGOR_PID" 2>/dev/null; then
      kill -9 "$IMAGOR_PID" 2>/dev/null || true
    fi
    wait "$IMAGOR_PID" 2>/dev/null || true
    if kill -0 "$IMAGOR_PID" 2>/dev/null; then
      echo "WARN: imagor PID $IMAGOR_PID still alive after cleanup" >&2
    fi
  fi
  if [ "$rc" -ne 0 ] && [ -f "$IMAGOR_LOG" ]; then
    echo "--- imagor log (exit=$rc) ---" >&2
    cat "$IMAGOR_LOG" >&2
    echo "--- end imagor log ---" >&2
  fi
  rm -f "$IMAGOR_LOG"
  exit "$rc"
}
trap cleanup EXIT

echo "Starting $IMAGOR_BIN on 127.0.0.1:$PORT (as nobody when root)..."
# Parent opens IMAGOR_LOG before privilege drop, so no world-writable mode is needed.
run_as_nobody "$IMAGOR_BIN" -imagor-unsafe -bind "127.0.0.1:$PORT" -vips-concurrency 1 >"$IMAGOR_LOG" 2>&1 &
IMAGOR_PID="$!"

python3 - "$PORT" "$SAVE_DIR" "$IMAGOR_LOG" <<'PY'
import hashlib
import os
import struct
import sys
import time
import urllib.error
import urllib.request
import zlib

port = int(sys.argv[1])
save_dir = sys.argv[2]
log_path = sys.argv[3]
base = f"http://127.0.0.1:{port}"

if save_dir:
    os.makedirs(save_dir, exist_ok=True)


def save_bytes(filename, data):
    if save_dir:
        with open(os.path.join(save_dir, filename), "wb") as f:
            f.write(data)


# Wait for server readiness using a minimal color PNG render.
ready = False
last_err = None
probe_url = f"{base}/unsafe/16x16/filters:format(png)/color:202838"
for _ in range(50):
    try:
        with urllib.request.urlopen(probe_url, timeout=2) as resp:
            if resp.status == 200 and resp.read(8) == b"\x89PNG\r\n\x1a\n":
                ready = True
                break
            last_err = f"unexpected response status={resp.status}"
    except Exception as exc:
        last_err = repr(exc)
        time.sleep(0.2)

if not ready:
    print(f"FAIL: imagor did not become ready (last_err={last_err})", file=sys.stderr)
    if os.path.exists(log_path):
        print(open(log_path, "r", errors="replace").read(), file=sys.stderr)
    sys.exit(1)


def paeth(a, b, c):
    p = a + b - c
    pa = abs(p - a)
    pb = abs(p - b)
    pc = abs(p - c)
    if pa <= pb and pa <= pc:
        return a
    if pb <= pc:
        return b
    return c


def decode_png_rgb(data):
    if data[:8] != b"\x89PNG\r\n\x1a\n":
        raise ValueError("invalid PNG signature")
    pos = 8
    width = height = bit_depth = color_type = None
    idat = bytearray()
    while pos < len(data):
        length = struct.unpack(">I", data[pos:pos + 4])[0]
        ctype = data[pos + 4:pos + 8]
        chunk = data[pos + 8:pos + 8 + length]
        pos += 12 + length
        if ctype == b"IHDR":
            width, height, bit_depth, color_type, comp, filt, interlace = struct.unpack(">IIBBBBB", chunk)
            if bit_depth != 8 or comp != 0 or filt != 0 or interlace != 0:
                raise ValueError(f"unsupported PNG IHDR: depth={bit_depth} comp={comp} filt={filt} interlace={interlace}")
        elif ctype == b"IDAT":
            idat.extend(chunk)
        elif ctype == b"IEND":
            break
    if width is None or height is None:
        raise ValueError("missing IHDR")
    bpp_map = {0: 1, 2: 3, 4: 2, 6: 4}
    if color_type not in bpp_map:
        raise ValueError(f"unsupported PNG color_type={color_type}")
    bpp = bpp_map[color_type]
    raw = zlib.decompress(bytes(idat))
    stride = width * bpp
    rows = []
    idx = 0
    prev = bytes(stride)
    for _ in range(height):
        ftype = raw[idx]
        idx += 1
        row = bytearray(raw[idx:idx + stride])
        idx += stride
        if ftype == 0:
            pass
        elif ftype == 1:
            for i in range(bpp, stride):
                row[i] = (row[i] + row[i - bpp]) & 0xFF
        elif ftype == 2:
            for i in range(stride):
                row[i] = (row[i] + prev[i]) & 0xFF
        elif ftype == 3:
            for i in range(stride):
                left = row[i - bpp] if i >= bpp else 0
                row[i] = (row[i] + ((left + prev[i]) >> 1)) & 0xFF
        elif ftype == 4:
            for i in range(stride):
                left = row[i - bpp] if i >= bpp else 0
                up = prev[i]
                up_left = prev[i - bpp] if i >= bpp else 0
                row[i] = (row[i] + paeth(left, up, up_left)) & 0xFF
        else:
            raise ValueError(f"unsupported PNG filter type {ftype}")
        rows.append(bytes(row))
        prev = rows[-1]
    return width, height, bpp, color_type, rows


def analyze(data, bg_rgb=(0x20, 0x28, 0x38)):
    w, h, bpp, color_type, rows = decode_png_rgb(data)
    changed = 0
    bright = 0
    min_x = w
    max_x = -1
    for row in rows:
        for px in range(w):
            x = px * bpp
            if color_type in (2, 6):
                r, g, b = row[x], row[x + 1], row[x + 2]
            else:
                r = g = b = row[x]
            if max(abs(r - bg_rgb[0]), abs(g - bg_rgb[1]), abs(b - bg_rgb[2])) > 16:
                changed += 1
            if r > 200 and g > 200 and b > 200:
                bright += 1
                if px < min_x:
                    min_x = px
                if px > max_x:
                    max_x = px
    bbox_w = (max_x - min_x + 1) if max_x >= min_x else 0
    return w, h, changed, bright, bbox_w


# base64url(UTF-8) of Russian test phrase with guillemets and Yo/Y-short/Hard-sign.
sample_b64 = "wqvQn9GA0L7QstC10YDQutCwINGI0YDQuNGE0YLQvtCyOiDQgdGRINCZ0Lkg0KrRisK7"

fonts = [
    ("montserrat-bold", "Montserrat-Bold-48"),
    ("montserrat-semibold", "Montserrat-SemiBold-48"),
    ("inter-regular", "Inter-Regular-48"),
    ("inter-semibold", "Inter-SemiBold-48"),
    ("jetbrains-mono-semibold", "JetBrains-Mono-SemiBold-48"),
]

digests = {}
for slug, font_arg in fonts:
    url = (
        f"{base}/unsafe/1200x200/filters:format(png)"
        f":text(b64:{sample_b64},40,center,{font_arg},ffffff,0,,1120,center,0,word,12,72)"
        f"/color:202838"
    )
    with urllib.request.urlopen(url, timeout=15) as resp:
        status = resp.status
        ctype = resp.headers.get("Content-Type", "")
        data = resp.read()
    # Save before asserting so failed renders remain available as CI artifacts.
    save_bytes(f"{slug}.png", data)
    assert status == 200, f"{font_arg}: status={status}"
    assert "image/png" in ctype, f"{font_arg}: content-type={ctype}"
    w, h, changed, bright, bbox_w = analyze(data)
    assert (w, h) == (1200, 200), f"{font_arg}: unexpected size {w}x{h}"
    assert changed >= 1000 and bright >= 300, (
        f"{font_arg}: text did not visibly render (changed={changed}, bright={bright})"
    )
    digest = hashlib.sha256(data).hexdigest()
    digests[slug] = digest
    print(f"OK: {font_arg:28} {w}x{h} bytes={len(data):5d} changed={changed:5d} bright={bright:5d} bbox_w={bbox_w:4d} sha256={digest[:12]}")

# Confirm all five font specs render distinctly (no collapse onto a single fallback font).
if len(set(digests.values())) != len(fonts):
    print(f"FAIL: font outputs collided: {digests}", file=sys.stderr)
    sys.exit(1)

# Verify wrapped multiline rendering with explicit align=low, wrap=word, spacing=10, dpi=72.
wrap_url = (
    f"{base}/unsafe/360x320/filters:format(png)"
    f":text(b64:{sample_b64},24,24,Montserrat-Bold-36,ffffff,0,,312,low,0,word,10,72)"
    f"/color:202838"
)
with urllib.request.urlopen(wrap_url, timeout=15) as resp:
    wrap_status = resp.status
    wrap_data = resp.read()
save_bytes("montserrat-bold-wrap.png", wrap_data)
assert wrap_status == 200, f"wrap test: status={wrap_status}"
w, h, changed, bright, bbox_w = analyze(wrap_data)
assert (w, h) == (360, 320), f"wrap test: unexpected size {w}x{h}"
assert changed >= 1000 and bright >= 300, (
    f"wrap test: text did not visibly render (changed={changed}, bright={bright})"
)
print(f"OK: {'Montserrat-Bold-36 (wrap)':28} {w}x{h} bytes={len(wrap_data):5d} changed={changed:5d} bright={bright:5d} bbox_w={bbox_w:4d}")

# Diagnostic probe (non-fatal): check Pango markup (<span letter_spacing="8192">) and < / & handling.
print("--- Pango markup & escaping probe ---")
probes = [
    ("pango-plain", "0J_RgNC-0LLQtdGA0LrQsA"),
    ("pango-letter-spacing", "PHNwYW4gbGV0dGVyX3NwYWNpbmc9IjgxOTIiPtCf0YDQvtCy0LXRgNC60LA8L3NwYW4-"),
    ("pango-raw-amp-lt", "QSAmIEIgPCBD"),
    ("pango-escaped-amp-lt", "QSAmYW1wOyBCICZsdDsgQw"),
]
probe_results = {}
for slug, b64 in probes:
    purl = (
        f"{base}/unsafe/1200x160/filters:format(png)"
        f":text(b64:{b64},24,center,Montserrat-Bold-48,ffffff,0,,0,low,0,word,0,72)"
        f"/color:202838"
    )
    try:
        with urllib.request.urlopen(purl, timeout=15) as resp:
            pdata = resp.read()
            save_bytes(f"{slug}.png", pdata)
            w, h, changed, bright, bbox_w = analyze(pdata)
            pdig = hashlib.sha256(pdata).hexdigest()[:12]
            probe_results[slug] = (resp.status, bbox_w, pdig)
            print(f"PROBE: {slug:22} status={resp.status} bytes={len(pdata):5d} changed={changed:5d} bright={bright:5d} bbox_w={bbox_w:4d} sha256={pdig}")
    except urllib.error.HTTPError as exc:
        body = exc.read(200).decode("utf-8", errors="replace").replace("\n", " ")
        probe_results[slug] = (exc.code, None, None)
        print(f"PROBE: {slug:22} HTTP {exc.code} body={body!r}")
    except Exception as exc:
        probe_results[slug] = (repr(exc), None, None)
        print(f"PROBE: {slug:22} ERROR {exc!r}")
if "pango-plain" in probe_results and "pango-letter-spacing" in probe_results:
    st_p, w_p, d_p = probe_results["pango-plain"]
    st_l, w_l, d_l = probe_results["pango-letter-spacing"]
    print(f"PROBE_SUMMARY: plain=(status={st_p}, bbox_w={w_p}, sha={d_p}) letter_spacing=(status={st_l}, bbox_w={w_l}, sha={d_l})")
PY
