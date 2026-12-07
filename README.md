# Clipbridge

A self-hosted shared clipboard. Open the same URL on any device, paste text or
drop a file, and every other open client sees it immediately. Nothing is written
to disk and nothing outlives the process.

See [design.md](design.md) for the reasoning behind the shape of this.

```
clipbridge/          the service: one Go binary, frontend embedded
  main.go            wiring, sweeper, graceful shutdown
  config.go          environment configuration, validated at startup
  hub.go             all state, behind one mutex
  client.go          one WebSocket connection
  server.go          routing, HTTP API, uploads and downloads
  auth.go            session cookies, API keys, origin enforcement
  web/               the whole frontend, served from go:embed
docker-compose.yml   loopback-only service in the existing stack
.env.example         every setting, with the required ones first
```

## Quick start

```sh
cp .env.example .env
python -c "import hashlib;print(hashlib.sha256(b'YOUR_PASSWORD').hexdigest())"  # APP_PASSWORD_SHA256
openssl rand -hex 32                                                            # SESSION_SECRET
openssl rand -hex 32                                                            # API_AUTH_TOKEN

docker compose up -d --build
curl -s 127.0.0.1:8090/health        # {"status":"ok"}
```

## How it runs

One container on the home server, published on loopback at `127.0.0.1:8090`.
`tailscale serve` on the host puts that port on the tailnet over HTTPS at the
machine's MagicDNS name, so `ports:` is the only path in and the compose file
declares no Docker network at all.

```
browser / phone (on the tailnet) → tailscaled on the box (tailscale serve, TLS)
                                 → 127.0.0.1:8090 → container
```

```sh
sudo tailscale serve --bg 8090      # → https://MACHINE.TAILNET.ts.net
```

`ALLOWED_ORIGINS` must be that exact `https://…ts.net` URL, or login fails with
`origin not allowed`. [DEPLOY.md](DEPLOY.md) is the whole procedure.

### On a laptop, without Docker

```sh
cd clipbridge
APP_PASSWORD_SHA256=$(printf 'hunter2' | sha256sum | cut -d' ' -f1) \
SESSION_SECRET=$(openssl rand -hex 32) \
API_AUTH_TOKEN=$(openssl rand -hex 32) \
ALLOWED_ORIGINS=http://127.0.0.1:8080 \
COOKIE_SECURE=false \
go run .
```

`COOKIE_SECURE=false` is only for plain-HTTP testing; behind `tailscale serve`
it stays `true`.

## From a terminal

Half the reason this exists rather than a phone app:

```sh
KEY=$API_AUTH_TOKEN
HOST=https://MACHINE.TAILNET.ts.net  # any device on the tailnet
# HOST=http://127.0.0.1:8090        # or on the box itself

cat notes.txt | curl --data-binary @- -H "X-API-Key: $KEY" $HOST/api/text   # paste
curl -s -H "X-API-Key: $KEY" $HOST/api/text                                 # read
curl -F "file=@shot.png" -H "X-API-Key: $KEY" $HOST/api/upload              # share a file
curl -s -H "X-API-Key: $KEY" $HOST/api/state | jq                           # everything
```

Either way `X-API-Key` is the only credential involved: being on the tailnet is
what gets a request to the box, and the key is what gets it past the app.

## HTTP API

| Method | Path | Notes |
|---|---|---|
| GET | `/` | the app, embedded in the binary |
| GET | `/health` | unauthenticated, no state leaked |
| POST | `/api/auth/login` | `{"password": "..."}`, sets the session cookie |
| POST | `/api/auth/logout` | clears it |
| GET | `/api/auth/me` | the frontend's probe on load |
| GET | `/ws` | WebSocket upgrade |
| POST | `/api/upload` | multipart, one part named `file` |
| GET | `/api/file/{id}` | the bytes; `410 Gone` once expired |
| GET | `/api/text` | current text as `text/plain` |
| POST | `/api/text` | raw body becomes the new text |
| GET | `/api/state` | snapshot as JSON |

`410` rather than `404` on an expired file, so a script can tell "it aged out"
from "that ID never existed". Downloads go through `http.ServeContent`, so range
requests and conditional headers work — mobile Safari will not play a video
without them.

Rejections: `413` past `MAX_FILE_BYTES`, `507` past `MAX_TOTAL_BYTES` with a
message naming the file that frees space first and when.

## Wire protocol

Every frame, both directions:

```json
{ "type": "text|file|expire|snapshot|ack|error|ping|pong", "clientId": "...", "seq": 41, "payload": {} }
```

- `text` — `{"content": "..."}`. Sent by clients on input, debounced 200 ms;
  rebroadcast by the server with a new `seq`.
- `file` — file metadata, server-originated after an upload. Bytes never travel
  over the socket.
- `expire` — `{"id": "..."}`, from the sweeper.
- `snapshot` — full state, sent once on connect.
- `ack` — to the sender only, so the UI can say "synced" rather than guess.
- `ping`/`pong` — application-level keepalive, because a browser cannot send a
  WebSocket ping frame. The server also sends protocol pings every 30 s.

`clientId` is generated per tab; a client ignores broadcasts carrying its own
ID, which is what stops the textarea being overwritten mid-keystroke by the echo
of what was just typed. Frames with a `seq` lower than the last applied one are
dropped, which cleans up out-of-order delivery after a reconnect.

## Configuration

| Var | Default | What |
|---|---|---|
| `REQUIRE_LOGIN` | `true` | `false` drops the password and API key; the next three are then ignored |
| `APP_PASSWORD_SHA256` | required | SHA-256 hex of the web login password |
| `SESSION_SECRET` | required | signs session cookies |
| `API_AUTH_TOKEN` | required | the `X-API-Key` value |
| `ALLOWED_ORIGINS` | required | comma-separated, checked on upgrade and on mutations |
| `LISTEN_ADDR` | `:8080` | bind address |
| `COOKIE_SECURE` | `true` | false only for plain-HTTP LAN testing |
| `FILE_TTL_SECONDS` | `300` | how long file bytes are held |
| `SWEEP_INTERVAL_SECONDS` | `30` | eviction tick |
| `MAX_FILE_BYTES` | `67108864` | per-upload ceiling |
| `MAX_TOTAL_BYTES` | `268435456` | across all live blobs |
| `HISTORY_SIZE` | `20` | text ring depth |
| `MAX_TEXT_BYTES` | `1048576` | ceiling on a single text value |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |

Startup fails loudly on a missing or nonsensical value rather than at the first
upload.

## Memory safety

Bytes live in RAM on a box that is also running other things, so an upload storm
is a denial of service against all of it. Limits are enforced before anything is
retained: `http.MaxBytesReader` on the request body for the per-file cap, a
check against the running total for the global one, and `mem_limit` in Compose
as a backstop.

Uploads use `r.MultipartReader()`, never `r.ParseMultipartForm`, which buffers
to `maxMemory` and then spills the rest to temp files — silently defeating the
whole design. `read_only: true` in Compose means a spill would fail loudly
instead of quietly working, and there is a test that points the temp directory
somewhere unusable and uploads 4 MiB through it.

The sweeper calls `debug.FreeOSMemory()` when it actually evicted something, so
RSS stops looking alarming after a large file ages out.

## Auth

`REQUIRE_LOGIN=false` turns all of this off: no login page, no "Sign out", and
scripts need no `X-API-Key`. It is meant for a deployment the network already
restricts, such as this one behind `tailscale serve`, and the server logs a
warning at startup when it is set. The `Origin` check below stays on either
way. It is what stops another website, open in a tailnet device's browser,
from writing to the clipboard; scripts send no `Origin` and are let through.

The rest of this section describes `REQUIRE_LOGIN=true`, the default.

Session cookie for browsers: the password is SHA-256'd and compared with
`subtle.ConstantTimeCompare`, and the cookie holds `expiry|HMAC(secret, expiry)`,
`HttpOnly`, `SameSite=Lax`, `Secure` unless disabled. 30 day expiry, because
retyping a password on a phone to paste a URL defeats the point. `X-API-Key`
for everything else, constant-time compared too.

Two things specific to the WebSocket:

1. Browsers cannot set headers on an upgrade, so the cookie is the only browser
   path. The handshake is an ordinary HTTP request, so the same middleware
   covers it.
2. **WebSockets are not subject to CORS.** A page on any other origin can open a
   socket and the cookie rides along, so the handshake checks `Origin` against
   `ALLOWED_ORIGINS` and rejects anything else.

This service holds passwords, tokens and 2FA codes in the normal course of use,
which is why it is only reachable on the tailnet (`serve`, never `funnel`). An
auth bug in this code is then not the only thing between the internet and the
buffer. The app password still matters: anything on the box can reach
`127.0.0.1:8090`, and anyone you share tailnet devices with can reach the
hostname unless the tailnet policy says otherwise.

The login rate limiter keys on the rightmost `X-Forwarded-For` entry, which is
the one `tailscale serve` appends; anything to its left came from the client.

## Tests

```sh
cd clipbridge && go test ./...
```

52 tests: the ring and its cap, byte accounting, expiry and the 410/404
distinction, both caps with their status codes, the no-filesystem guarantee,
cookie forgery and expiry, login rate limiting, foreign-origin rejection over
both HTTP and the WebSocket, snapshot-on-connect, echo suppression, and a
stalled client being dropped without blocking the hub, plus the
REQUIRE_LOGIN=false mode keeping its origin check.

The frontend was driven in Chrome as well: login, live text sync between two
tabs, upload with its countdown, download, the QR overlay, and a clean console.
The rendered QR was decoded back to the page URL with an independent decoder.

The race detector needs cgo and a C compiler, which were not available here, so
`go test -race ./...` has not been run — worth doing on the box before
deploying. `TestHubUnderConcurrentLoad` exercises the same paths and will catch
a deadlock, but it is not a substitute.

The QR encoder in `web/qr.js` was verified against an independent
implementation (`qrcode-generator`) across versions 1–10: function patterns and
un-masked data regions identical, format information decoding back to the
expected error correction level and mask with a valid BCH remainder, and the
chosen mask confirmed as the minimum-penalty one.

## Deviations from the design

Four things the design did not specify, all noted in the code:

- **`MAX_TEXT_BYTES`** (1 MiB). Text has no TTL and the ring keeps
  `HISTORY_SIZE` copies of it, so without a ceiling an enormous paste becomes
  exactly the memory problem the file caps exist to prevent.
- **Login rate limiting** (10 attempts per minute per IP). A shared password
  reachable from the internet deserves something between it and an unbounded
  guessing loop.
- **Expired-ID tombstones** (bounded at 1024, 24 h). The design asks for `410`
  rather than `404` on an expired file, which is not answerable once the map
  entry is gone; remembering the IDs of recently swept files is what makes the
  distinction real.
- **Inline versus attachment on download.** Images, video, audio, plain text and
  PDFs are served inline; everything else is an attachment, and uploads are
  served with `nosniff` and a sandboxing CSP. Uploaded bytes come back from the
  app's own origin, so an HTML or SVG payload would otherwise be stored XSS
  against the session.

## Deferred

Designed for, not built: text TTL, burn-after-reading files, optional Postgres
persistence, and end-to-end encryption with the key in the URL fragment. The
last one is the only one that changes the threat model, and it only matters once
the server stops being fully trusted.
