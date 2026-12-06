# Clipbridge — Design

A self-hosted bridge between the devices on my network. Open the same URL in a browser on any device, paste text or drop a file, and every other open client sees it immediately. Nothing is written to disk and nothing outlives the process: text lives in a bounded ring buffer, file bytes live in memory and are dropped 5 minutes after upload.

## Goals

- Paste on one device, read on another, with no visible delay and no manual refresh.
- Same for files, including screenshots pasted straight from the clipboard.
- Zero persistence. A container restart wipes everything, on purpose.
- Auth and deployment shaped like the existing services on the box (session cookie or `X-API-Key`, Docker Compose). Originally reachable over the Cloudflare tunnel; now served on the tailnet with `tailscale serve` (see DEPLOY.md). The Cloudflare notes below are kept as written.

## Non-goals

- Durable storage or history beyond the current session. Anything worth keeping goes somewhere that is actually a store.
- Multi-user or per-user namespaces. One password, one shared buffer, all devices see the same thing.
- Conflict-free merging. Last write wins.
- Large file transfer. Bytes sit in RAM on a box that is also running Postgres and other services, so there is a hard ceiling.

## Architecture

One Go binary. It serves the static frontend, terminates the WebSocket, accepts uploads, and holds all state in a mutex-guarded struct. One container in the existing Compose stack, no volumes.

```
browser (laptop) ─┐
browser (phone)  ─┼── WS /ws ────► hub ──► broadcast to all clients
curl / script    ─┘   POST /api/upload   │
                      GET  /api/file/{id}│
                                         ├── text: current + ring(20)
                                         └── files: map[id]*blob (bytes + expiresAt)
                                                     ▲
                                         sweeper ────┘ every 30s
```

Go rather than Node or Python because the whole thing is a single static binary in a distroless image, it redeploys in seconds, and goroutine-per-connection is the natural shape for a broadcast hub. The frontend is one HTML file with vanilla JS served from an embedded FS (`go:embed`), so there is no build step and no second container. React would only earn its place if the history view gets complicated, and it will not.

WebSocket rather than SSE plus POST because the traffic is bidirectional and one connection type is less code than two. Library: `github.com/coder/websocket`.

## State model

```go
type Hub struct {
    mu      sync.RWMutex
    text    Entry            // current clipboard text
    history []Entry          // ring, newest last, cap HISTORY_SIZE
    files   map[string]*Blob
    bytes   int64            // sum of len(Blob.Data), for the global cap
    clients map[*Client]struct{}
    seq     uint64           // monotonic, assigned by server
}

type Blob struct {
    ID        string    // 16 random hex chars, not guessable
    Name      string    // sanitized, display only
    MIME      string
    Data      []byte
    Size      int64
    CreatedAt time.Time
    ExpiresAt time.Time
}
```

Text has no TTL. It is replaced when someone pastes something new and the previous value is pushed onto the ring. The ring exists only so an accidental overwrite is recoverable within the session.

Files expire at `CreatedAt + FILE_TTL`. The sweeper deletes the map entry, subtracts from `bytes`, and broadcasts an `expire` message so open clients grey out the link instead of handing the user a dead download.

Because the blobs are plain `[]byte`, dropping the map entry is enough for the GC to reclaim them. Go will not necessarily hand the pages back to the OS right away though, so RSS can look alarming after a large upload even once the file is gone. The sweeper calls `debug.FreeOSMemory()` when it actually evicted something, which keeps the container's reported usage honest and stops it from tripping the memory limit for no reason.

## Memory safety

Holding files in RAM on a shared box means an upload storm is a denial of service against everything else on it. Three limits, all enforced before any bytes are retained:

| Limit | Default | Enforcement |
|---|---|---|
| `MAX_FILE_BYTES` | 64 MiB | `http.MaxBytesReader` on the request body, 413 on overflow |
| `MAX_TOTAL_BYTES` | 256 MiB | checked against `Hub.bytes` before accepting, 507 when full |
| container `mem_limit` | 512 MiB | Compose, backstop if the above are misconfigured |

One detail that matters: **do not use `r.ParseMultipartForm`**. It buffers up to `maxMemory` and then spills the remainder to temp files under `/tmp`, which silently defeats the entire in-memory design. Use `r.MultipartReader()` and copy the part into a capped `bytes.Buffer` instead. If belt and braces are wanted, run the container with a read-only root filesystem so a spill would fail loudly rather than quietly working.

## Wire protocol

Every frame both directions:

```json
{
  "type": "text | file | expire | snapshot | ack",
  "clientId": "b3f1...",
  "seq": 41,
  "payload": { }
}
```

`clientId` is generated in the browser on load and attached to everything that client sends. When a broadcast comes back carrying its own ID, the client ignores it. Without this the textarea gets overwritten mid-keystroke by the echo of what was just typed, which makes the app feel broken in exactly the way that is hard to debug later.

`seq` is a server-assigned counter. Clients drop any frame whose `seq` is lower than the last one applied, which cleans up out-of-order delivery after a reconnect.

**Payloads**

- `text` — `{ "content": "..." }`. Client sends on input, debounced 200 ms. Server stores, increments `seq`, rebroadcasts.
- `file` — `{ "id", "name", "size", "mime", "expiresAt" }`. Server-originated only, emitted after a successful upload. Clients render a download link and a countdown from `expiresAt`.
- `expire` — `{ "id" }`. Server-originated, from the sweeper.
- `snapshot` — `{ "text", "history": [...], "files": [...], "seq" }`. Sent once immediately after the WebSocket opens, so a newly opened tab is in sync without a separate fetch.
- `ack` — `{ "seq" }`. Server to sender only, so the UI can show "synced" rather than guessing.

File bytes never travel over the WebSocket. A 64 MiB frame would sit in the connection's write buffer and block every text message queued behind it, and the browser would have to base64 it first, costing a third more memory on both ends for nothing.

## HTTP API

| Method | Path | Notes |
|---|---|---|
| GET | `/` | static SPA, embedded |
| GET | `/health` | unauthenticated, no state leaked |
| POST | `/api/auth/login` | `{ "password": "..." }`, sets session cookie |
| POST | `/api/auth/logout` | clears cookie |
| GET | `/api/auth/me` | probe for the frontend on load |
| GET | `/ws` | WebSocket upgrade |
| POST | `/api/upload` | multipart, one part named `file` |
| GET | `/api/file/{id}` | serves bytes, `410 Gone` once expired |
| GET | `/api/text` | current text as `text/plain`, for CLI use |
| POST | `/api/text` | raw body becomes the new text, for CLI use |
| GET | `/api/state` | snapshot as JSON, for scripting |

`410` rather than `404` on an expired file so a script can tell "it aged out" from "that ID never existed".

Downloads go through `http.ServeContent` with a `bytes.Reader`, which gets range requests and conditional headers for free. That matters for video, where mobile Safari issues a range request before it will play anything.

The `/api/text` pair exists so `cat foo.txt | curl --data-binary @- -H "X-API-Key: ..." host/api/text` works from a terminal. That is half the reason to build this rather than use a phone app.

## Auth

Same shape as the summarizer service, for one mental model across the stack.

**Session cookie** for browsers. `POST /api/auth/login` takes a password, SHA-256s it, and compares against `APP_PASSWORD_SHA256` with `subtle.ConstantTimeCompare`. On success it sets a cookie containing `expiry|HMAC-SHA256(SESSION_SECRET, expiry)`, `HttpOnly`, `SameSite=Lax`, `Secure` when `COOKIE_SECURE=true`. 30 day expiry, since retyping a password on a phone to paste a URL defeats the point.

**`X-API-Key`** matching `API_AUTH_TOKEN` for scripts and anything non-browser. Constant-time compare here too.

Middleware wraps everything except `/health`, the login page, and its assets.

Two things specific to the WebSocket:

1. Browsers cannot set custom headers on a WebSocket handshake, so the cookie is the only browser auth path. The handshake is a normal HTTP request, so the same middleware covers it, but the API-key branch is unreachable from a browser and that is fine.
2. **WebSockets are not subject to CORS.** A malicious page in another tab can open a socket to this service and the cookie rides along. So the upgrade handler validates `Origin` against `ALLOWED_ORIGINS` and rejects anything else. `coder/websocket` requires the origin check to be configured explicitly rather than defaulting it away.

This service holds passwords, tokens, and 2FA codes in the normal course of use, which is a stronger reason to get the above right than the feature list suggests. If Cloudflare Access is already fronting other services, putting it in front of this one as well costs nothing and means an auth bug in this code is not the only thing standing between the internet and the buffer.

## Configuration

| Var | Default | What |
|---|---|---|
| `APP_PASSWORD_SHA256` | required | SHA-256 hex of the web login password |
| `SESSION_SECRET` | required | long random string, signs session cookies |
| `API_AUTH_TOKEN` | required | random hex, the `X-API-Key` value |
| `LISTEN_ADDR` | `:8080` | bind address |
| `ALLOWED_ORIGINS` | required | comma-separated, checked on WS upgrade |
| `COOKIE_SECURE` | `true` | set false only for plain-HTTP LAN testing |
| `FILE_TTL_SECONDS` | `300` | how long file bytes are held |
| `SWEEP_INTERVAL_SECONDS` | `30` | eviction tick |
| `MAX_FILE_BYTES` | `67108864` | per-upload ceiling |
| `MAX_TOTAL_BYTES` | `268435456` | across all live blobs |
| `HISTORY_SIZE` | `20` | text ring depth |

Password hash, same one-liner as the other service:

```
python -c "import hashlib;print(hashlib.sha256(b'YOUR_PASSWORD').hexdigest())"
```

## Deployment

```yaml
services:
  clipbridge:
    build: ./clipbridge
    env_file: .env
    ports:
      - "127.0.0.1:8090:8080"
    mem_limit: 512m
    read_only: true
    restart: unless-stopped
```

No volumes, which is the design rather than an omission. Published on loopback only, with the Cloudflare tunnel providing the sole external route, so nothing is reachable from the LAN broadcast domain by accident. `read_only: true` guarantees the no-disk claim.

No Docker network either: cloudflared runs as a host service on the box, so it reaches this through the published port rather than by container name. That makes `ports:` the only path in.

The tunnel needs `noTLSVerify` off and nothing special otherwise; cloudflared proxies WebSockets natively. Watch the idle timeout on the tunnel, which is why the client sends a ping every 30 s.

## Frontend behaviour

A single page: a large textarea, a file list with countdowns, a history strip, a connection dot.

- `paste` listener on `document`. Screenshots arrive in `event.clipboardData.files` as real `File` objects, so Ctrl+V of an image uploads it with no file picker. This is the single highest-value interaction in the app.
- Drag and drop on the body.
- Copy button calling `navigator.clipboard.writeText`. Selecting text by hand on a phone is miserable enough to make people stop using the tool.
- A QR code of the URL, rendered client-side, so a new device joins without typing an IP.
- Reconnect with exponential backoff, 1 s to 30 s, plus an immediate retry on `visibilitychange` when the tab comes back. Laptops sleep, sockets die, and a silently dead socket is indistinguishable from "nobody has pasted anything," which is the worst failure mode this app has.

## Failure modes

| Failure | Behaviour |
|---|---|
| Container restart | everything gone, clients reconnect and receive an empty snapshot |
| Client sleeps then wakes | backoff reconnect, snapshot resyncs, `seq` discards stale frames |
| Two devices type at once | last write wins, both converge on the highest `seq` |
| Upload exceeds per-file cap | 413 before any bytes are retained, toast in the UI |
| Total memory cap reached | 507, message names the oldest file and its remaining TTL |
| Slow client | per-client send buffer of 16 messages, then close; a stalled reader must not block the hub |

## Build order

1. Hub with WebSocket broadcast, in-memory string, `clientId` echo suppression. Text sync works end to end.
2. Static page: textarea, connection dot, reconnect.
3. Auth middleware, login page, origin check.
4. Upload, download, blob map, size caps.
5. Sweeper and `expire` broadcast, countdowns in the UI.
6. Paste and drag-drop handlers, copy button, QR, history strip.
7. Compose service, tunnel route.

## Deferred

Designed for, not built:

- **Text TTL.** Same sweeper, a second timer. Worth it if the buffer ends up holding credentials for days.
- **Per-file "burn after reading."** Delete on first successful `GET` rather than on the clock.
- **Optional Postgres persistence.** The stack already has an instance; one `(id, kind, content, created_at)` table would survive restarts. Deliberately out of scope now, because "nothing hits disk" is a security property worth keeping until it is actively painful to keep.
- **End-to-end encryption** with a key in the URL fragment, so the server holds ciphertext it cannot read. Real work, and only meaningful once the server stops being fully trusted.