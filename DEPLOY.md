# Deploying clipbridge

How `clip.aidenpaleczny.com` is served: one container on the home server,
published on loopback, reached by the cloudflared that already runs on the box.

```
browser / phone → Cloudflare edge → Access policy → tunnel
                → cloudflared (systemd, on the box) → 127.0.0.1:8090 → container
```

The tunnel and the domain were already working for the other services. Adding
this one meant a published application route and an Access application —
nothing about the tunnel itself changed, and cloudflared was never restarted.

---

## 1. The shape, and why the compose file looks like it does

cloudflared runs as a host service, not a container:

```sh
systemctl status cloudflared        # active (running), --token …
```

Because it is on the host, it reaches clipbridge through the published port,
`127.0.0.1:8090`. Two consequences, both already baked into
`docker-compose.yml`:

- **`ports:` is load-bearing.** It is the only path in, not a convenience for
  local `curl`. Dropping it takes the service offline.
- **There is no `networks:` stanza.** An external `tunnel` network only matters
  when a containerised cloudflared has to resolve this by service name. Naming
  one that does not exist makes `docker compose up` fail before the container
  starts.

Loopback binding is deliberate: `127.0.0.1:8090:8080` means the LAN cannot reach
it at all, and the tunnel is the sole external route.

---

## 2. Set the environment

In `.env` on the server:

```
ALLOWED_ORIGINS=https://clip.aidenpaleczny.com
COOKIE_SECURE=true
```

Both matter:

- `ALLOWED_ORIGINS` is checked on the WebSocket handshake, and it is an exact
  match on scheme, host and port. `http://` instead of `https://`, or a stray
  trailing slash inside the value, and the page will load while the socket is
  refused with a 403 — the app looks alive but never syncs. It is
  comma-separated, so a local entry can sit alongside the public one:
  `https://clip.aidenpaleczny.com,http://127.0.0.1:8090`.
- `COOKIE_SECURE=true` is correct here — everything is HTTPS at the edge.

Values must be bare — no surrounding quotes, no trailing `#` comment on the same
line. An inline comment becomes part of the value, and `COOKIE_SECURE=true  # …`
fails at startup with `must be a boolean`.

Confirm the three secrets are real, not the placeholders: `APP_PASSWORD_SHA256`
must be 64 hex characters, and `SESSION_SECRET` and `API_AUTH_TOKEN` at least 16
each. Changing `SESSION_SECRET` signs every existing device out.

---

## 3. Start it, and check the origin before touching Cloudflare

```sh
docker compose up -d --build
curl -s 127.0.0.1:8090/health        # {"status":"ok"}
docker compose logs -f clipbridge
```

A healthy start logs one line:

```
level=INFO msg="clipbridge listening" addr=:8080 origins=[https://clip.aidenpaleczny.com] …
```

Get that `curl` passing first. If the origin is down, everything downstream
reports a 502 that looks like a tunnel misconfiguration and is not one.

`.env` is read at container creation, so after editing it use
`docker compose up -d --force-recreate clipbridge` — a plain `restart` keeps the
old values and is a genuinely confusing way to lose an afternoon.

---

## 4. Add the published application route

The tunnel is token-run and therefore dashboard-managed; there is no local
`config.yml` to edit. Zero Trust → **Networks → Tunnels** → the tunnel →
**Configure** → **Published application routes** → *Add a route*:

| Field | Value |
|---|---|
| Hostname | `clip` |
| Domain | `aidenpaleczny.com` |
| Path | *(empty — the field is a regex, and empty matches everything)* |
| Type | `HTTP` |
| URL | `127.0.0.1:8090` |

The scheme comes from the Type dropdown, so the URL field takes the bare
`127.0.0.1:8090` — not `http://127.0.0.1:8090`.

Use the IPv4 literal, not `localhost`. Docker published the port on IPv4
loopback only; `localhost` resolves to `::1` first on Debian, and cloudflared
would get connection-refused on the IPv6 attempt — a 502 that looks exactly like
a wrong port.

The proxied DNS record is created automatically. Leave `noTLSVerify` off under
*Additional application settings*: the origin hop is plain HTTP inside the box,
so TLS verification never applies. Nothing needs restarting.

WebSockets need no configuration — cloudflared proxies them natively, and they
are on by default at the edge. The browser client sends an application-level
ping every 30 s, which keeps an idle tunnel connection from being reaped.

---

## 5. Cloudflare Access

Zero Trust → **Access → Applications** → **Self-hosted**:

- Application domain: `clip.aidenpaleczny.com`
- Policy: `Allow`, with an *Emails* rule listing one address.

This is what stands between the internet and a buffer that holds passwords and
2FA codes in normal use. The app's own password is the second layer, not the
only one.

### What this does to the `curl` workflow

Access intercepts **every** request to the hostname, including scripted ones. An
email policy can only be satisfied by completing a login in a browser, so a
`curl` with no Access credentials gets an HTML login page — or a 302 to
`…cloudflareaccess.com` — instead of JSON. The `X-API-Key` header never gets a
chance to matter, because the request does not reach the container.

Two things therefore work today, and one does not:

- **From the box or over SSH**, `http://127.0.0.1:8090` bypasses Cloudflare
  entirely. `X-API-Key` alone, exactly as documented in the README.
- **From a browser anywhere**, the Access login is completed once and the
  `CF_Authorization` cookie rides along afterwards.
- **Scripting `https://clip.aidenpaleczny.com` from off the network** does not,
  and cannot with an email-only policy.

If that last case is wanted: Access → **Service Auth → Service Tokens** → create
one, then add a second policy on the application with action **Service Auth**
including that token. Both credentials then travel together:

```sh
curl --data-binary @- \
  -H "CF-Access-Client-Id: $CF_ACCESS_CLIENT_ID" \
  -H "CF-Access-Client-Secret: $CF_ACCESS_CLIENT_SECRET" \
  -H "X-API-Key: $API_AUTH_TOKEN" \
  https://clip.aidenpaleczny.com/api/text
```

If anything external monitors `/health`, give that path its own Bypass policy;
otherwise Access answers the probe with a login page.

---

## 6. Verify

Confirm Access is actually in front, from a machine with no session:

```sh
curl -sI https://clip.aidenpaleczny.com/health | head -1
```

A `302` to `cloudflareaccess.com` is the correct answer — it proves the policy
is attached. A `200` with the app's JSON means the application is not covering
this hostname, and the service is public with only its own password on it.

Then in a browser at `https://clip.aidenpaleczny.com`:

1. Complete the Access login, then log in with the app password.
2. **Watch the connection dot go green and read `connected`.** That is the real
   test — it means the WebSocket completed through the tunnel and the origin
   check passed. Everything else can work while this is broken.
3. Type something, open the same URL on a phone, confirm it appears without a
   refresh.
4. Ctrl+V a screenshot; confirm it uploads and counts down.
5. Use the QR button to join a new device without typing the hostname.

---

## Troubleshooting

| Symptom | Cause |
|---|---|
| `502 Bad Gateway` | cloudflared cannot reach `127.0.0.1:8090`. Check `curl -s 127.0.0.1:8090/health` on the box first — usually the container is down, the route says `localhost` and resolved to `::1`, or `ports:` was removed. |
| Page loads, dot stuck on `offline`/`connecting` | `ALLOWED_ORIGINS` does not exactly match `https://clip.aidenpaleczny.com`. Container logs show the rejected upgrade. |
| Login succeeds, then bounces back to the login screen | `COOKIE_SECURE=true` while reaching it over plain HTTP, or `SESSION_SECRET` changed since the cookie was issued. |
| `curl` returns an HTML login page or a 302 | Access is intercepting, as designed. Use `127.0.0.1:8090` on the box, or a service token (§5). |
| `curl -sI` returns `200` from off-network with no login | Access is *not* intercepting. Check the application domain matches the hostname exactly. |
| Container exits at boot with `… is required` / `must be a boolean` | `.env` problem — placeholder value, inline `#` comment, or surrounding quotes. |
| `docker compose up` fails on a missing network | Something re-added a `networks:` stanza. There is no external network in this setup (§1). |
| Upload fails with a Cloudflare-branded error, no app log line | The edge caps request bodies at 100 MB on Free and Pro plans. The 64 MiB `MAX_FILE_BYTES` default sits under it; raising it past ~100 MB moves the rejection to the edge, where the app's own 413 message never appears. |
| Everything is empty after a deploy or reboot | Working as designed. No volumes, nothing on disk; a restart wipes text and files. |

## Limits worth keeping in mind

- `mem_limit: 512m` against a `MAX_TOTAL_BYTES` of 256 MiB leaves room for the
  Go runtime and one in-flight upload. Raise both together, or neither.
- `read_only: true` is what makes the no-disk claim enforceable rather than
  aspirational. Leave it on.
- Files are gone `FILE_TTL_SECONDS` after upload (default 5 minutes) and the
  text buffer dies with the container. This is a transfer buffer, not storage.
- The box also runs other containers on 8000, 8080 and 5432. 8090 is this one.

## Running it on a laptop instead

The compose file declares no external network, so it comes up anywhere. Only the
environment differs: `ALLOWED_ORIGINS=http://127.0.0.1:8090` and
`COOKIE_SECURE=false`, then open <http://127.0.0.1:8090>.

Keeping those two values in an uncommitted `docker-compose.override.yml` rather
than editing `.env` back and forth means the deployable settings stay put —
Compose merges the override automatically, and it is ignored on the server if
you do not copy it there.
