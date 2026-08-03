# Exposing clipbridge over the Cloudflare tunnel

Getting `clip.aidenpaleczny.com` pointed at the container, on the box that
already runs the tunnel. Assumes the tunnel and the domain are working for the
other services; this only adds a hostname to them.

Pick any subdomain — `clip` is used throughout below.

---

## 1. Know which way cloudflared reaches the container

Everything else depends on this, and it is the single most common reason the
hostname returns 502. Check how cloudflared runs on the box:

```sh
docker ps --filter name=cloudflared     # a container?
systemctl status cloudflared            # or a host service?
```

**A — cloudflared is a container.** It reaches clipbridge by container name over
a shared Docker network. The origin URL is `http://clipbridge:8080` (the port
*inside* the container, not the published one).

Both containers must be on the same network. `docker-compose.yml` already joins
`tunnel` as an external network, so confirm that is the network cloudflared is
on, and that the name matches exactly:

```sh
docker network ls
docker inspect cloudflared --format '{{json .NetworkSettings.Networks}}'
```

Compose prefixes networks it creates with the project name, so the real name may
be something like `stack_tunnel`. If so, use that name in `docker-compose.yml`.
If the network does not exist yet: `docker network create tunnel`.

With this topology the published port is optional — dropping `ports:` entirely
means nothing is on the host at all. Keeping it is handy for `curl` from the box
itself, and harmless, since it publishes to loopback only.

**B — cloudflared is a host service.** It reaches clipbridge through the
published port. The origin URL is `http://127.0.0.1:8090`. Keep the `ports:`
line, and the `networks:` stanza is unnecessary — delete both it and the
top-level `networks:` block.

---

## 2. Set the environment for internet access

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
  comma-separated, so you can keep a local entry alongside the public one:
  `https://clip.aidenpaleczny.com,http://127.0.0.1:8090`.
- `COOKIE_SECURE=true` is correct over the tunnel (everything is HTTPS at the
  edge). Leave it `false` only for plain-HTTP testing.

Values must be bare — no surrounding quotes, no trailing `#` comment on the same
line. An inline comment becomes part of the value, and `COOKIE_SECURE=true  # …`
fails at startup with `must be a boolean`.

Confirm the three secrets are real, not the placeholders: `APP_PASSWORD_SHA256`
must be 64 hex characters, and `SESSION_SECRET` and `API_AUTH_TOKEN` at least 16
each. Changing `SESSION_SECRET` signs every existing device out.

---

## 3. Add the public hostname

### If the tunnel is managed from the dashboard

Zero Trust → **Networks → Tunnels** → your tunnel → **Configure** → **Public
Hostname** → *Add a public hostname*:

| Field | Value |
|---|---|
| Subdomain | `clip` |
| Domain | `aidenpaleczny.com` |
| Path | *(blank)* |
| Service type | `HTTP` |
| URL | `clipbridge:8080` (topology A) or `127.0.0.1:8090` (topology B) |

The proxied DNS record is created for you. Nothing under *Additional application
settings* needs changing — leave `noTLSVerify` off, since the origin is plain
HTTP inside the trusted network, and TLS verification does not apply.

### If the tunnel is managed by a local `config.yml`

Add an ingress rule **above** the catch-all:

```yaml
ingress:
  - hostname: clip.aidenpaleczny.com
    service: http://clipbridge:8080     # or http://127.0.0.1:8090
  # … your existing rules …
  - service: http_status:404            # must stay last
```

Then create the DNS record and restart:

```sh
cloudflared tunnel route dns <TUNNEL_NAME> clip.aidenpaleczny.com
sudo systemctl restart cloudflared      # or: docker restart cloudflared
```

WebSockets need no special configuration — cloudflared proxies them natively,
and they are enabled by default on the Cloudflare side. The browser client sends
an application-level ping every 30 s, which keeps an idle tunnel connection from
being reaped.

---

## 4. Start it

```sh
docker compose up -d --build
docker compose logs -f clipbridge
```

A healthy start logs one line:

```
level=INFO msg="clipbridge listening" addr=:8080 origins=[https://clip.aidenpaleczny.com] …
```

`.env` is read at container creation, so after editing it use
`docker compose up -d --force-recreate clipbridge` — a plain `restart` keeps the
old values and is a genuinely confusing way to lose an afternoon.

---

## 5. Put Cloudflare Access in front (recommended)

The app's own password is not the only thing that should stand between the
internet and a buffer that will hold passwords and 2FA codes in normal use. If
Access already fronts the other services, adding it here costs nothing.

Zero Trust → **Access → Applications** → *Add an application* → **Self-hosted**:

- Application domain: `clip.aidenpaleczny.com`
- Policy: `Allow`, with an *Emails* rule listing your own address (or whatever
  the other services use).

**The catch, and it matters here:** Access intercepts *every* request, including
`curl`. Scripts will get an HTML login page instead of JSON, which breaks the
`/api/text` workflow that is half the point of the service. Two ways out:

1. **Service token (preferred).** Access → **Service Auth → Service Tokens** →
   create one. Add a second policy on the application with action **Service
   Auth**, including that token. Then send both sets of credentials:

   ```sh
   curl --data-binary @- \
     -H "CF-Access-Client-Id: $CF_ACCESS_CLIENT_ID" \
     -H "CF-Access-Client-Secret: $CF_ACCESS_CLIENT_SECRET" \
     -H "X-API-Key: $API_AUTH_TOKEN" \
     https://clip.aidenpaleczny.com/api/text
   ```

2. **Bypass `/api/`** with a policy on a path-scoped application. Simpler, but it
   hands the whole API surface back to the app's own `X-API-Key` alone — which
   is the situation Access was added to improve on.

If anything external monitors `/health`, give that path its own Bypass policy;
otherwise Access will answer the probe with a login page.

---

## 6. Verify

```sh
# from anywhere
curl -s https://clip.aidenpaleczny.com/health          # {"status":"ok"}

# with Access service token, if configured
curl -s -H "X-API-Key: $API_AUTH_TOKEN" \
     -H "CF-Access-Client-Id: $CF_ACCESS_CLIENT_ID" \
     -H "CF-Access-Client-Secret: $CF_ACCESS_CLIENT_SECRET" \
     https://clip.aidenpaleczny.com/api/state
```

Then in a browser at `https://clip.aidenpaleczny.com`:

1. Log in with the password behind `APP_PASSWORD_SHA256`.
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
| `502 Bad Gateway` | cloudflared cannot reach the origin. Wrong service URL, or the two containers are not on the same network. Check `docker inspect` for both. |
| Page loads, dot stuck on `offline`/`connecting` | `ALLOWED_ORIGINS` does not exactly match `https://clip.aidenpaleczny.com`. Container logs show the rejected upgrade. |
| Login succeeds, then bounces back to the login screen | `COOKIE_SECURE=true` while reaching it over plain HTTP, or `SESSION_SECRET` changed since the cookie was issued. |
| `curl` returns an HTML login page | Cloudflare Access is intercepting. Use a service token (§5). |
| Container exits at boot with `… is required` / `must be a boolean` | `.env` problem — placeholder value, inline `#` comment, or surrounding quotes. |
| Upload fails with a Cloudflare-branded error, no app log line | The edge caps request bodies at 100 MB on Free and Pro plans. The 64 MiB `MAX_FILE_BYTES` default sits under it; raising it past ~100 MB moves the rejection to the edge, where the app's own 413 message never appears. |
| Everything is empty after a deploy or reboot | Working as designed. No volumes, nothing on disk; a restart wipes text and files. |

## Limits worth keeping in mind

- `mem_limit: 512m` against a `MAX_TOTAL_BYTES` of 256 MiB leaves room for the
  Go runtime and one in-flight upload. Raise both together, or neither.
- `read_only: true` is what makes the no-disk claim enforceable rather than
  aspirational. Leave it on.
- Files are gone `FILE_TTL_SECONDS` after upload (default 5 minutes) and the
  text buffer dies with the container. This is a transfer buffer, not storage.

## Testing locally instead

`docker compose up` fails on a machine without the `tunnel` network. For a local
run, comment out both the `networks: [tunnel]` line and the top-level
`networks:` block, then set `ALLOWED_ORIGINS=http://127.0.0.1:8090` and
`COOKIE_SECURE=false`, and open <http://127.0.0.1:8090>.

Keeping those differences in a `docker-compose.override.yml` instead means the
committed compose file stays deployable — Compose merges the override
automatically, and it is ignored on the server if you do not copy it there.
