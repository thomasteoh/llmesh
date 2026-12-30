# Client

This page connects a machine that runs a model server to the router. Every field is in the [client configuration reference](../reference/client-config.md).

## What it needs

- An HTTP server that answers `POST /v1/chat/completions`. `llama-server` from llama.cpp reports the most about itself. vLLM, LM Studio, Ollama and MLX's server work through the same API.
- Outbound access to the router. No inbound port.
- A client token. On the **Clients** page, under **Add a client**, give the machine a name and select **Create token**. The portal shows the token once, with a button for a config file that already contains it.

The token starts with `ct-`. It is not an API key and cannot send requests. [Keys](../guides/keys.md) explains the difference.

## Run the binary

A router run from the published image serves client binaries of its own version, with no sign-in:

```bash
curl -fL -o llmesh-client https://llmesh.example.com/downloads/llmesh-client-linux-amd64
chmod +x llmesh-client
./llmesh-client -version
```

The other builds are `llmesh-client-linux-arm64`, `llmesh-client-darwin-arm64` and `llmesh-client-darwin-amd64`. On macOS, clear the quarantine flag before the first run:

```bash
xattr -cr llmesh-client
```

Write `config.yaml`:

```yaml
router_url: "wss://llmesh.example.com/ws/client"
router_token: "ct-yourname-yourtoken"
models:
  - endpoint: "http://127.0.0.1:8080"
```

Keep the file readable only by the user that runs the client, because the token is in it. Then start it:

```bash
chmod 600 config.yaml
./llmesh-client -config ./config.yaml
```

`-config` defaults to `/config.yaml`. The client reads the file once, at start, so restart it after a change.

## Run it in a container

The project publishes no client image. The repository's compose file builds one:

```bash
git clone https://github.com/thomasteoh/llmesh
cd llmesh
cp client/config.yaml.example client/config.yaml   # then edit it
docker compose -f docker-compose.client.yml up -d --build
```

Inside the container `127.0.0.1` is the container. The compose file maps `host.docker.internal` to the host, so use `http://host.docker.internal:8080` as the endpoint. The model server must listen on an address the container can reach, not on the host's loopback only.

The container runs as uid 10001, which must be able to read `client/config.yaml`.

## What the client works out itself

For each entry under `models` the client asks the endpoint:

| It needs | It uses | Set it by hand when |
|---|---|---|
| The model's name | `name`, else the first model in `/v1/models` | The server lists several models, or lists a file path |
| Context size | `context_size`, else llama.cpp's `/props`, else what `/v1/models` reports | The server reports none, as MLX's does |
| Images and audio | `modalities`, else llama.cpp's `/props` | The model takes images and the server is not llama.cpp |
| Jobs at once | `max_concurrent`, else the slots llama.cpp reports, else 1 | The server is not llama.cpp and can run several |

`llama-server` divides its context between its `--parallel` slots, and the client reports the size of one slot. That is the largest prompt one request can have.

With several endpoints and no `max_concurrent`, the client adds up their slots and also limits each model to its own endpoint's share. Setting the top-level `max_concurrent` replaces this. Only limits set by hand then apply to single models.

## Check that it worked

The client logs one line for each model and one for the connection:

```text
level=INFO msg="ws: model props" model=qwen3-30b-a3b endpoint=http://127.0.0.1:8080 context_size=32768 context_train=262144 total_slots=4 modalities=[]
level=INFO msg="ws: registered with router" models="[...]" max_concurrent=4
```

The **Clients** page shows the machine as connected with its slots and models. To send a request to this machine and no other, name it after an `@`:

```bash
curl https://llmesh.example.com/v1/chat/completions \
  -H "Authorization: Bearer $LLMESH_KEY" \
  -d '{"model":"qwen3-30b-a3b@workstation","messages":[{"role":"user","content":"Say hello."}]}'
```

| Log line | Cause |
|---|---|
| `ws: connect error` | Wrong address, no route, a proxy that does not pass WebSocket upgrades, or a refused token. The client tries again after 1 second, doubling to 60 |
| `ws: backend not ready yet, will keep checking` | The model server is down or still loading. The client connects anyway and offers the model when the server is ready |
| `ws: backend not answering health checks, withdrawing its model` | Three checks in a row failed |
| `ws: model withdrawn after repeated failures` | The server is up but three requests in a row failed |

## When the model server fails

The client checks each endpoint every 15 seconds. After three missed checks it withdraws the model, and it offers it again at the next check that succeeds. A server that is busy with requests is not counted as down for missing a check.

It also withdraws a model that answers checks but fails requests: three failed requests in a row take it out for 30 seconds, and each repeat doubles that, up to 10 minutes. [Failures and recovery](../architecture/reliability.md) covers what happens to the requests.

## Use the machine locally as well

`local_api_addr` opens an OpenAI-compatible endpoint on the machine that goes straight to the model server:

```yaml
local_api_addr: "127.0.0.1:8089"
```

It answers `POST /v1/chat/completions` and `GET /v1/models`. Its requests share the client's slots with jobs from the router and get the next free slot first. They count as the owner's own use, so [Share when idle](../guides/sharing.md) sees them. The router records no usage for them.

It refuses requests from web pages. Without a token it also refuses requests that address it by a hostname other than `localhost`.

!!! warning
    The local API needs no key unless `local_api_token` is set. Set one before binding it to an address other machines can reach.

## Stopping

On SIGTERM the client tells the router to send no more jobs, lets running ones finish for up to 60 seconds, then hands back the rest. The router retries those on another client if none of the answer has been sent. `shutdown_drain` changes the time, and `0s` hands everything back at once. A second signal stops the client without waiting.

Whatever stops the process must wait longer than `shutdown_drain` before killing it. The compose file sets `stop_grace_period: 90s`. [Services](services.md) covers systemd and launchd.
