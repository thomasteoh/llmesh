# Router

This page takes a router from nothing to a TLS endpoint with an owner account and a backup. Every setting is in the [router configuration reference](../reference/router-config.md).

## Run it with Docker Compose

Requires Docker or Podman with Compose. The published image is `ghcr.io/thomasteoh/llmesh`, for `linux/amd64` and `linux/arm64`.

1. Make a directory for the config and state:

    ```bash
    mkdir -p llmesh/data && cd llmesh
    ```

2. Write `config.yaml`. Every field has a default, so this is enough:

    ```yaml
    server:
      port: 53002
    ```

3. Write `docker-compose.yml`:

    ```yaml
    services:
      llmesh-router:
        image: ghcr.io/thomasteoh/llmesh:latest
        command: ["-state", "/data/state.db"]
        ports:
          - "127.0.0.1:53002:53002"
        volumes:
          - ./config.yaml:/config.yaml:ro,z
          - ./data:/data:z
        restart: unless-stopped
    ```

    `-state` is required here. Without it the router writes to `/state.db`, outside the volume, where its user cannot write.

4. Let the container write to `data`. It runs as uid 10001:

    ```bash
    sudo chown -R 10001:10001 data
    ```

    With rootless Podman, leave the owner alone and add this to the service instead:

    ```yaml
        userns_mode: keep-id:uid=10001,gid=10001
    ```

5. Start it and read the log:

    ```bash
    docker compose up -d
    docker compose logs llmesh-router
    ```

    The log has a line containing `llmesh-router listening on` with the version and address.

The image's health check requests `http://127.0.0.1:53002/health` inside the container. If `server.port` changes, the container reports unhealthy although the router works. Keep 53002 inside and change the published port instead.

### Build the image from source

The repository's `docker-compose.yml` builds from source. It reads `router/config.yaml` and keeps state in `router/data`.

```bash
git clone https://github.com/thomasteoh/llmesh
cd llmesh
cp router/config.yaml.example router/config.yaml
mkdir -p router/data && sudo chown -R 10001:10001 router/data
docker compose up -d --build
```

The image also builds the client and shim for Linux and macOS and serves them under `/downloads/`. The build argument `INCLUDE_CLIENTS=false` leaves them out and shortens the build.

## Run it as a binary

Releases publish the image only. Build a binary with Go 1.26 or later:

```bash
git clone https://github.com/thomasteoh/llmesh
cd llmesh
CGO_ENABLED=0 go build -ldflags "-s -w -X main.version=$(git describe --tags)" \
  -o llmesh-router ./router/cmd/router/
mkdir -p data
./llmesh-router -config router/config.yaml.example -state data/state.db
```

| Flag | Default |
|---|---|
| `-config` | `/config.yaml` |
| `-state` | `/state.json`, which means `/state.db`. A path ending in `.json` is read once as a legacy state file and replaced by a database of the same name |

A router run as a binary serves files under `/downloads/` from the host's `/downloads` directory. If that directory is missing, the download links in the portal return 404. [Services](services.md) covers starting it at boot.

## Create the first account

Open `http://127.0.0.1:53002/portal/`. With no accounts in the database, the router redirects to **Create the first account**. The account becomes the owner, the role that can do everything. A password has at least 8 characters and at most 72 bytes.

!!! warning
    The setup page asks for no secret. Whoever opens it first owns the router. Finish this step while the port is reachable only from the host or over an SSH tunnel.

To reach a router on another host for this step:

```bash
ssh -L 53002:127.0.0.1:53002 router-host
```

The page redirects to the sign-in form once an account exists.

## Set the public address

The portal writes the router's address into its setup instructions, the client configs it generates, the callback addresses for [sign-in providers](../guides/sign-in.md) and the links it emails. It uses the first of these that is set:

1. **Public address** in the portal's General settings
2. `host` in `config.yaml`. The router treats the example value `llmesh.example.com` as not set
3. The address the browser used: `X-Forwarded-Host` if `trust_proxy_headers` is on and the proxy sends it, otherwise the `Host` header

Links in emails use only the first two, because whoever asks for a sign-in link chooses the headers. With neither set, the router sends no links and the page says that the address is missing.

Set the first or second if people open the portal under a different name than clients use. Enter a hostname, or `host:port`, without a scheme. The portal shows which address is in effect.

Generated client and shim configs start with `wss://`, or with `ws://` when the portal was opened over plain HTTP. Callback addresses and email links use `https` only if the router terminates TLS itself or [trusts the proxy's headers](#tell-the-router-about-the-proxy).

## Reverse proxy and TLS

The proxy has to do four things: terminate TLS, pass WebSocket upgrades on `/ws/client`, pass streamed bytes on at once, and leave long requests open.

Caddy does all four with its defaults:

```caddyfile
llmesh.example.com {
	@private path /metrics /health
	respond @private 404
	reverse_proxy 127.0.0.1:53002
}
```

nginx has to be told:

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl;
    server_name llmesh.example.com;
    ssl_certificate     /etc/ssl/llmesh/fullchain.pem;
    ssl_certificate_key /etc/ssl/llmesh/privkey.pem;

    client_max_body_size 8m;

    location ~ ^/(metrics|health)$ { return 404; }

    location / {
        proxy_pass http://127.0.0.1:53002;
        proxy_http_version 1.1;

        proxy_set_header Host              $host;
        proxy_set_header X-Forwarded-Host  $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;

        proxy_set_header Upgrade    $http_upgrade;
        proxy_set_header Connection $connection_upgrade;

        proxy_buffering off;
        proxy_read_timeout 65m;
        proxy_send_timeout 65m;
    }
}
```

| Setting | Why |
|---|---|
| `client_max_body_size` | Match `server.max_request_mb`, 8 by default and at most 15. Below it, nginx refuses requests the router would take |
| `proxy_buffering off` | The router sends no header that turns buffering off. With it on, streamed answers arrive in lumps or all at the end |
| `proxy_read_timeout` | A non-streaming answer sends nothing until it is complete, for up to `timeouts.batch_minutes`, 60 by default. Streams get a comment line at least every 15 seconds and the WebSocket a ping every 30, so they need far less |

### Tell the router about the proxy

By default the router ignores forwarded headers and sees every request as coming from the proxy. Per-address rate limits then cover everyone together, the audit log and address rules see the proxy, and the session cookie lacks the `Secure` flag. Once every request comes through a proxy that sets the headers, add this and restart:

```yaml
server:
  port: 53002
  trust_proxy_headers: true
  trusted_proxy_hops: 1
```

`trusted_proxy_hops` is how many proxies in a row add an entry to `X-Forwarded-For`. The router takes the caller's address that many entries from the right, so entries a caller adds are not believed. Use 2 for a CDN in front of nginx. When the header has more entries than hops, the router logs a warning that names the setting.

!!! warning
    With `trust_proxy_headers: true`, a caller who reaches the router's port directly chooses the address the router sees. Publish the port on `127.0.0.1` or firewall it so only the proxy can connect.

### Check the proxy

```bash
# 401 from the router, so requests get through
curl -s -o /dev/null -w '%{http_code}\n' https://llmesh.example.com/v1/models

# An answer that prints piece by piece, so nothing buffers
curl -N https://llmesh.example.com/v1/chat/completions \
  -H "Authorization: Bearer $LLMESH_KEY" \
  -d '{"model":"any","stream":true,"messages":[{"role":"user","content":"Count to 20."}]}'
```

A client that logs `ws: registered with router` proves the WebSocket path. After signing in through the proxy, **Sessions** on the Account page shows the address the router took for the browser.

## Data directory

Everything the router stores is in one SQLite database in WAL mode, at the `-state` path. That is three files while it runs:

```text
state.db
state.db-wal
state.db-shm
```

The router creates them readable by its own user only. They hold accounts, keys and tokens as hashes, policies, aliases, usage, the request log and the audit log. Prompts and answers are not stored. [Stored data](../architecture/data.md) lists the contents and how long each is kept.

!!! warning
    The database holds some secrets as plain text: OAuth client secrets, OIDC refresh tokens, the SMTP password, and webhook addresses and signing secrets. Protect a backup as you protect the original.

## Back up and restore

Take a backup with SQLite's own command, which is safe while the router runs. The image has no `sqlite3`, so run it on the host as root or as the owner of the files:

```bash
umask 077
sqlite3 data/state.db ".backup 'state-backup.db'"
sqlite3 state-backup.db "PRAGMA integrity_check;"
```

The second command prints `ok`. The result is one file with everything in it.

Without `sqlite3`, stop the router and copy all three files together.

!!! warning
    Do not copy `state.db` alone. While the router runs, recent changes, and on a new router all of them, are in `state.db-wal`. A clean stop moves them into `state.db`, but in 0.3.3 and earlier it does not.

To restore:

1. Stop the router: `docker compose stop llmesh-router`.
2. Move `state.db`, `state.db-wal` and `state.db-shm` out of the data directory. An old `-wal` file beside a restored database can corrupt it.
3. Copy the backup to `data/state.db` and give it to the router's user: `sudo chown 10001:10001 data/state.db`.
4. Start the router and sign in.

!!! warning
    A restore brings back the access that existed at the time of the backup. Keys and client tokens revoked since then work again, and accounts disabled since then are enabled. Revoke and disable them again before letting callers in.

Keep `config.yaml` with the backup. It is the only other file the router reads.

## Stopping

On SIGTERM the router stops dispatching, tells queued and running requests that it is shutting down, writes its buffered figures and exits, within 30 seconds. Waiting requests are not kept for the next start, so callers have to send them again. Clients and shims reconnect by themselves, waiting one second at first and up to a minute between tries.
