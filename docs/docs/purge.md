---
description: Evict cached source images, derived result storage variants, and in-memory pixel cache entries via the optional internal HTTP purge server.
keywords:
  - imagor purge
  - imagor cache invalidation
  - imagor http purge
  - imagor result storage purge
---

# HTTP Purge

imagor provides an optional internal HTTP server for invalidating cached source objects, processed result variants, and in-memory `VIPS_CACHE` entries on demand. It is disabled by default and intended to listen on an internal/loopback interface.

## Configuration

```dotenv
IMAGOR_PURGE_BIND=127.0.0.1:9091  # Bind address for internal purge server. Disabled if unset
IMAGOR_PURGE_TOKEN=secret-token   # Required Bearer token when IMAGOR_PURGE_BIND is set
IMAGOR_PURGE_MAX_ITEMS=2000       # Max result items listed/processed per request (default 2000)
```

CLI equivalents: `-imagor-purge-bind`, `-imagor-purge-token`, `-imagor-purge-max-items`.

If `IMAGOR_PURGE_BIND` is set while `IMAGOR_PURGE_TOKEN` is empty, imagor fails fast at startup.

## Endpoint

`POST /purge`

- Requires header `Authorization: Bearer <IMAGOR_PURGE_TOKEN>` (validated with constant-time comparison; missing or invalid token returns `401 Unauthorized`).
- Accepts `Content-Type: application/json` with a request body limit of `64 KiB` (`413` if exceeded, `415` on non-JSON `Content-Type`).
- Non-`POST` methods return `405 Method Not Allowed`.
- `image` (and any entry in `variants`) must be non-empty, contain no ASCII control bytes (`0x00..0x1f`, `0x7f`), and contain no path traversal segments (`..`, `%2e%2e`); violations return `400 Bad Request`.

### Request Body

```json
{
  "image": "photos/2026/sample.jpg",
  "dry_run": false,
  "scope": "all",
  "variants": []
}
```

- `image` (required string): source image path or URL.
- `dry_run` (optional bool, default `false`): when `true`, inspects storage without deleting objects or evicting caches.
- `scope` (optional string, default `"all"`): `"all"`, `"source"`, or `"results"`.
- `variants` (optional `[]string`): explicit imagor request paths to stat/delete when result listing is unavailable (`digest` or `original` result path styles).

### Response Body (`200 OK`)

```json
{
  "image": "photos/2026/sample.jpg",
  "dry_run": false,
  "source": {
    "configured": true,
    "key": "photos/2026/sample.jpg",
    "found": true,
    "status": "removed"
  },
  "results": {
    "configured": true,
    "list_supported": true,
    "truncated": false,
    "items": [
      {
        "key": "photos/2026/sample.0123456789abcdef0123_800x600.webp",
        "name": "sample.0123456789abcdef0123_800x600.webp",
        "status": "removed"
      }
    ]
  }
}
```

Item and source status values:

- `dry_run: true`: `"found"` or `"absent"`.
- `dry_run: false`: `"removed"`, `"absent"`, or `"error"` (with an `"error"` message field).

## Storage and Cache Behavior

- **Source storage (`Storages`):** computes the storage key via `StoragePathStyle.Hash(image)` (or `image` directly when using `original`), checks presence via `Stat`, and deletes on `dry_run: false`. Missing objects report `"absent"` rather than an error.
- **Result storage (`ResultStorages`) with `size` or `suffix` path styles:**
  - Normalizes `<stem>.` using each storage's own `safeChars`, `PathPrefix`, and `BaseDir`, then lists matching keys:
    - `FileStorage`: reads only the parent directory via `os.ReadDir`, strictly confined within `BaseDir`, ignoring symlinks and never following symlinked directories.
    - `S3Storage`: runs paginated `ListObjectsV2` up to `IMAGOR_PURGE_MAX_ITEMS` (setting `truncated: true` if more items exist) and deletes matched keys via batched `DeleteObjects`.
  - Applies an exact suffix filter (`<stem>.<20hex>(?:_\d+x\d+)?(?:\.[A-Za-z0-9]+)?`, covering `.json` for `/meta/` and extensionless source images) so neighboring files with a shared prefix (such as `foo.jpg.bak` or `foo_bar.jpg`) are never touched.
- **Result storage with `digest` or `original` path styles (or custom storages without `List`):** returns `list_supported: false`. If `variants` are supplied, computes each result key via `ResultStoragePathStyle.HashResult(imagorpath.Parse(v))` (or `p.Path` for `original`) and runs `Stat` / `Delete`.
- **In-memory cache (`VIPS_CACHE_SIZE`):** on `dry_run: false`, evicts the source image key from the ristretto in-memory pixel cache (`DeleteFromCache`). Note that libvips's native operation cache (`VIPS_MAX_CACHE_*`, disabled by default) does not support per-key invalidation through `vipsgen`.
