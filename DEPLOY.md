# Deploying clipbridge

How clipbridge is served: one container on the home server, published on
loopback, put on the tailnet over HTTPS by `tailscale serve` on the host.

```
browser / phone (on the tailnet) → WireGuard → tailscaled (on the box)
                → tailscale serve, TLS terminated → 127.0.0.1:8090 → container
```

The URL is the server's MagicDNS name, `https://MACHINE.TAILNET.ts.net` below.
Substitute your own; `tailscale serve status` prints it.

---

## 1. The shape, and why the compose file looks like it does

tailscaled runs on the host, not in a container, so it reaches clipbridge
through the published port, `127.0.0.1:8090`. Already baked into
`docker-compose.yml`:

- **`ports:` is load-bearing.** It is the only path in. Dropping it takes the
  service offline.
- **Loopback only.** `127.0.0.1:8090:8080` means neither the LAN nor the tailnet
  can reach the container directly on 8090. The one way in is through
  `tailscale serve`, which is HTTPS and only answers devices on your tailnet.
- **No `networks:` stanza.** Nothing needs to resolve this by container name.

Why `tailscale serve` rather than opening `http://100.x.y.z:8090`:

- **The session cookie is `Secure`.** Over plain HTTP the browser drops it and
  login bounces straight back to the login screen. `COOKIE_SECURE=false` works
  around that, but then the cookie travels unencrypted.
- **The clipboard API needs a secure context.** The "copy" buttons use
  `navigator.clipboard`, which browsers only expose over HTTPS (or on
  localhost).
- **One stable origin.** `ALLOWED_ORIGINS` is an exact match. A single MagicDNS
  hostname is simpler to keep right than a list of IPs and ports.

---

## 2. Enable MagicDNS and HTTPS on the tailnet

One-time, in the Tailscale admin console → **DNS**:

- **MagicDNS**: enabled.
- **HTTPS Certificates**: enabled.

The certificate then comes from Let's Encrypt automatically on first use. Note
that the machine name ends up in the public Certificate Transparency logs.
Rename the machine first if that name matters to you.

---

## 3. Set the environment

In `.env` on the server:

```
ALLOWED_ORIGINS=https://MACHINE.TAILNET.ts.net
COOKIE_SECURE=true
REQUIRE_LOGIN=false        # optional, see below
```

- `REQUIRE_LOGIN=false` removes the app's own password page and the API key, so
  being on the tailnet is the only check. Leave it `true` (the default) if
  anyone you share tailnet devices with should not see your clipboard, or
  restrict access in the tailnet policy instead (§6). With it off,
  `APP_PASSWORD_SHA256`, `SESSION_SECRET` and `API_AUTH_TOKEN` are ignored and
  can be left empty.

- `ALLOWED_ORIGINS` is checked on **login**, on the WebSocket handshake and on
  every upload and text POST. It is an exact match on scheme, host and port.
  If it still says the old Cloudflare hostname, the page loads but the password
  is rejected with `origin not allowed`. It is comma-separated, so other entries
  can sit alongside: `https://MACHINE.TAILNET.ts.net,http://127.0.0.1:8090`.
  A rejection now logs the exact `Origin` the browser sent, so
  `docker compose logs clipbridge | grep origin` shows the value to paste in.
- `COOKIE_SECURE=true` is correct here because the browser only ever sees HTTPS.

Values must be bare: no surrounding quotes, and no trailing `#` comment on the
same line. An inline comment becomes part of the value, and
`COOKIE_SECURE=true  # …` fails at startup with `must be a boolean`.

With `REQUIRE_LOGIN=true`, confirm the three secrets are real, not the placeholders: `APP_PASSWORD_SHA256`
must be 64 hex characters, and `SESSION_SECRET` and `API_AUTH_TOKEN` at least 16
each. Changing `SESSION_SECRET` signs every existing device out.

---

## 4. Start it, and check the origin before touching Tailscale

```sh
docker compose up -d --build --force-recreate
curl -s 127.0.0.1:8090/health        # {"status":"ok"}
docker compose logs -f clipbridge
```

A healthy start logs one line:

```
level=INFO msg="clipbridge listening" addr=:8080 origins=[https://MACHINE.TAILNET.ts.net] …
```

Make sure `origins=[…]` shows the tailnet hostname. `.env` is read when the
container is created, so after editing it use
`docker compose up -d --force-recreate clipbridge`. A plain `restart` keeps the
old values. That is the most likely reason a corrected `.env` still says
`origin not allowed`.

---

## 5. Put it on the tailnet

On the server:

```sh
sudo tailscale serve --bg 8090
tailscale serve status
```

`status` should show `https://MACHINE.TAILNET.ts.net` (tailnet only) proxying
to `http://127.0.0.1:8090`. `--bg` makes the configuration persistent, so it
survives reboots and tailscaled restarts. To remove it:
`sudo tailscale serve --https=443 off`.

If 443 on this machine is already used by another service's `serve` config,
give clipbridge its own port instead (`sudo tailscale serve --bg --https=8443 8090`).
The origin then includes the port: `ALLOWED_ORIGINS=https://MACHINE.TAILNET.ts.net:8443`.

This is `serve`, not `funnel`. Do not run `tailscale funnel` against this port.
That would put a buffer of passwords and 2FA codes on the public internet with
only the app password in front of it.

WebSockets pass through `serve` with no extra configuration. The browser client
sends an application-level ping every 30 s, which keeps idle connections from
being dropped by NATs along the way.

---

## 6. Access control

The tailnet is the outer layer: only devices signed in to your tailnet can
resolve or reach the hostname. With `REQUIRE_LOGIN=true` the app password is a
second layer. With it `false`, the tailnet is the only layer, so the policy
below decides who can read the clipboard.

If you share devices on your tailnet with other people, or use tags, restrict
who can reach this machine on 443 in the tailnet policy file (Access controls).
For example, let only your own user reach it:

```jsonc
{
  "grants": [
    { "src": ["you@example.com"], "dst": ["tag:homeserver"], "ip": ["443"] }
  ]
}
```

Adjust to match how your existing policy is written.

### Scripting

With `REQUIRE_LOGIN=false`, scripts need no credentials at all. Drop the
`X-API-Key` header below. With it `true`, that header is the only credential a
script needs:

```sh
HOST=https://MACHINE.TAILNET.ts.net      # from any device on the tailnet
HOST=http://127.0.0.1:8090               # on the box itself

cat notes.txt | curl --data-binary @- -H "X-API-Key: $API_AUTH_TOKEN" $HOST/api/text
```

---

## 7. Verify

From a device on the tailnet:

```sh
curl -s https://MACHINE.TAILNET.ts.net/health        # {"status":"ok"}
```

From a device **not** on the tailnet (a phone with Tailscale switched off), the
same request should fail to resolve or connect. If it succeeds, something is
exposing the service publicly. Check `tailscale funnel status`.

Then in a browser at `https://MACHINE.TAILNET.ts.net`:

1. Log in with the app password, or with `REQUIRE_LOGIN=false` go straight to
   the app; there is no "Sign out" button.
2. **Watch the connection dot go green and read `connected`.** That means the
   WebSocket completed and the origin check passed.
3. Type something, open the same URL on a phone, and confirm it appears without
   a refresh.
4. Paste a screenshot with Ctrl+V. Confirm it uploads and counts down.
5. Use the QR button to join a new device without typing the hostname.

---

## Troubleshooting

| Symptom | Cause |
|---|---|
| Page loads, password rejected with `origin not allowed` | `ALLOWED_ORIGINS` does not exactly match the address bar, or the container was not recreated after editing `.env`. The log line `origin not allowed origin=…` shows the value the browser sent. |
| Page loads, dot stuck on `offline`/`connecting` | Same cause, on the WebSocket upgrade. |
| Login succeeds, then bounces back to the login screen | Reaching it over plain HTTP (e.g. `http://100.x.y.z:8090`) while `COOKIE_SECURE=true`. Use the `https://…ts.net` URL instead. Or `SESSION_SECRET` changed since the cookie was issued. |
| Copy buttons do nothing | Not a secure context: you are on `http://`. Use the HTTPS URL. |
| `502` / connection refused from `serve` | The container is down. Run `curl -s 127.0.0.1:8090/health` on the box first. Also check `ports:` is still there. |
| Certificate error on first visit | HTTPS Certificates is not enabled in the admin console (§2), or the first certificate is still being issued. Wait a few seconds and retry. |
| Hostname does not resolve | MagicDNS is off, or this device is not connected to Tailscale. |
| Container exits at boot with `… is required` / `must be a boolean` | `.env` problem: a placeholder value, an inline `#` comment, or surrounding quotes. |
| Everything is empty after a deploy or reboot | Working as designed. There are no volumes and nothing on disk, so a restart wipes text and files. |

## Limits worth keeping in mind

- `mem_limit: 512m` against a `MAX_TOTAL_BYTES` of 256 MiB leaves room for the
  Go runtime and one in-flight upload. Raise both together, or neither.
- `read_only: true` is what makes the no-disk claim enforceable rather than
  aspirational. Leave it on.
- Files are gone `FILE_TTL_SECONDS` after upload (default 5 minutes), and the
  text buffer dies with the container. This is a transfer buffer, not storage.
- There is no edge body-size cap any more, so `MAX_FILE_BYTES` is the only
  limit on an upload.
- The box also runs other containers on 8000, 8080 and 5432. 8090 is this one.

## Running it on a laptop instead

Only the environment differs: `ALLOWED_ORIGINS=http://127.0.0.1:8090` and
`COOKIE_SECURE=false`, then open <http://127.0.0.1:8090>.

Keep those two values in an uncommitted `docker-compose.override.yml` rather
than editing `.env` back and forth. That way the deployable settings stay put.
Compose merges the override automatically, and it does nothing on the server
unless you copy it there.
