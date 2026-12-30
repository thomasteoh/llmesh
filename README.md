# llmesh

[![Unit tests](https://github.com/thomasteoh/llmesh/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/thomasteoh/llmesh/actions/workflows/test.yml)

llmesh is a self-hosted router for language models. It gives a group of machines that run models one HTTP address, which accepts requests in the OpenAI and Anthropic formats. The router queues each request, sends it to a connected machine that serves the model, and passes the answer back.

Documentation: <https://thomasteoh.github.io/llmesh/>

## How it fits together

```mermaid
flowchart LR
    A["Applications and scripts"] -->|"HTTP, API key (sk-)"| R["llmesh router<br/>API, scheduler, portal, SQLite"]
    C["llmesh-client"] -->|"WebSocket, client token (ct-)"| R
    S["llmesh-shim"] -->|"WebSocket, client token (ct-)"| R
    C --> L["llama.cpp or another<br/>OpenAI-compatible server"]
    S --> H["Hosted API or<br/>local command"]
```

- The **router** checks API keys, queues and schedules requests, converts between API formats, and serves the web portal. It runs no models. Its state is one SQLite file.
- The **client** runs beside a model server and passes requests to it.
- The **shim** does the same for a hosted API, such as OpenAI's or Anthropic's, or for a local command.

Clients and shims open the connection to the router, so the machines they run on need no inbound port. The arrows show who connects to whom.

## What it does

- **API formats.** OpenAI chat completions, OpenAI Responses and Anthropic messages, streamed or not, with tool calls, images and JSON schema output where the model supports them. Requests are converted to the chat completions format for the model server.
- **Scheduling.** A client takes its owner's requests first, then orders the rest by the key's priority and by age. A request prefers a client that has already seen the start of its prompt.
- **Retries.** A request whose client fails before any output is queued again, for up to three attempts in all. A request that the model server rejects as invalid is not repeated.
- **Aliases.** A name can stand for several models in order of preference. It can also add instructions, fix settings, and check answers against a JSON schema.
- **Access.** Roles, teams, model access rules, policies, and API keys limited to certain models or endpoints. A client can be private, shared, or shared only while its owner is not using it.
- **Sign-in.** Passwords, and optionally GitHub, Google, OpenID Connect or an emailed link.
- **Usage.** Tokens, cost and speed by user, key and model, with daily and monthly budgets.
- **Operations.** Request timings, an audit log, webhooks, a health endpoint and Prometheus metrics.
- **Optional request changes.** A response cache, merging of identical requests, and shortening of old tool results. All are off by default.

## Requirements

| Part | Needs |
|---|---|
| Router | Docker or Podman for the published image (`linux/amd64`, `linux/arm64`), or Go 1.26.2 or later to build it. Callers and clients must be able to reach its port, 53002 by default. |
| Client | Linux or macOS, on x86-64 or ARM64. A model server it can reach over HTTP, and outbound access to the router. |
| Shim | The same systems. Outbound access to the router and to the API it calls. |

## Quick start

This runs a router, a small model and a client on one machine. It needs Docker, curl and [llama.cpp](https://github.com/ggml-org/llama.cpp), whose server program is `llama-server`.

**1. Start the router.** Its config file may be this short, because every setting has a default.

```bash
mkdir llmesh && cd llmesh
echo 'name: llmesh' > router.yaml
docker run -d --name llmesh-router --restart unless-stopped \
  -p 53002:53002 \
  -v "$PWD/router.yaml:/config.yaml:ro,z" \
  -v llmesh-data:/data \
  ghcr.io/thomasteoh/llmesh:latest -state /data/state.db
curl http://localhost:53002/health
```

**2. Create the first account.** Open <http://localhost:53002>. The first account owns the router. Sign in with it.

**3. Create a client token.** On the **Clients** page, under **Add a client**, enter a name and select **Create token**. Copy the token, which is shown once.

**4. Start a model.** In a second terminal, this downloads a model of about 800 MB on the first run and listens on port 8080:

```bash
llama-server -hf ggml-org/gemma-3-1b-it-GGUF
```

**5. Connect it.** In a third terminal, in the `llmesh` directory, with your token in place of `ct-yourname-yourtoken`:

```bash
curl -o llmesh-client http://localhost:53002/downloads/llmesh-client-linux-amd64
chmod +x llmesh-client
cat > client.yaml <<'YAML'
router_url: "http://localhost:53002"
router_token: "ct-yourname-yourtoken"
models:
  - name: "gemma-3-1b"
    endpoint: "http://localhost:8080"
YAML
./llmesh-client -config client.yaml
```

The other builds end in `linux-arm64`, `darwin-arm64` and `darwin-amd64`.

**6. Send a request.** Create a key on the **API keys** page and use it here:

```bash
curl http://localhost:53002/v1/chat/completions \
  -H "Authorization: Bearer sk-yourname-yourkey" \
  -H "Content-Type: application/json" \
  -d '{"model":"gemma-3-1b","messages":[{"role":"user","content":"Say hello."}]}'
```

The config file that the portal offers for download uses `wss://`, for a router behind TLS. With the plain HTTP router above, use the address shown in step 5.

To run it for other people, read [Security](#security) and the [router deployment guide](https://thomasteoh.github.io/llmesh/deploy/router/).

## Endpoints

| Endpoint | Purpose | Access |
|---|---|---|
| `POST /v1/chat/completions` | OpenAI chat completions | API key |
| `POST /v1/responses` | OpenAI Responses | API key |
| `POST /v1/messages` | Anthropic messages | API key |
| `POST /v1/messages/count_tokens` | Estimated prompt length | API key |
| `GET /v1/models` | Models and aliases the key can use | API key |
| `GET /v1/models/slots` | Free slots for each of those models | API key |
| `/portal/` | Web portal, and its API for scripts | Session or portal token |
| `/ws/client` | Connections from clients and shims | Client token |
| `GET /health` | Status, and activity by model | None |
| `GET /metrics` | Prometheus metrics | None |
| `GET /downloads/` | Client and shim programs | None |

Send the API key as `Authorization: Bearer <key>` or `x-api-key: <key>`. The [API reference](https://thomasteoh.github.io/llmesh/reference/api/) has the fields, and [Errors](https://thomasteoh.github.io/llmesh/reference/errors/) the status codes.

## Security

- **Create the first account before others can reach the router.** Until one exists, whoever opens the portal first can create it, and it owns the router.
- **Put TLS in front.** The router serves plain HTTP, and keys, tokens and prompts travel in the requests. Set `server.trust_proxy_headers: true` only when a proxy that sets `X-Forwarded-For` is in front.
- **Limit the open endpoints if needed.** `/health`, `/metrics` and `/downloads/` need no credentials. The first two name the models being served, but no user, key or client.
- **Protect the state file.** Keys, tokens and passwords are stored hashed. Sign-in client secrets, OpenID Connect refresh tokens, the SMTP password, and webhook addresses and signing secrets are stored as plain text.
- **Know where prompts go.** The router does not write prompts or answers to disk. The machine that runs a request receives its prompt, though not the sender's name, and a shim passes it to the API it is set up for.
- **Keep the client's local API on loopback,** or set `local_api_token`. It is off unless `local_api_addr` is set.

[SECURITY.md](SECURITY.md) has the full list and explains how to report a vulnerability.

## Documentation

| Section | Pages |
|---|---|
| Architecture | [Overview](https://thomasteoh.github.io/llmesh/architecture/overview/), [request lifecycle](https://thomasteoh.github.io/llmesh/architecture/request-lifecycle/), [scheduling](https://thomasteoh.github.io/llmesh/architecture/scheduling/), [reliability](https://thomasteoh.github.io/llmesh/architecture/reliability/), [data](https://thomasteoh.github.io/llmesh/architecture/data/), [security](https://thomasteoh.github.io/llmesh/architecture/security/) |
| Deploy | [Start](https://thomasteoh.github.io/llmesh/deploy/), [router](https://thomasteoh.github.io/llmesh/deploy/router/), [client](https://thomasteoh.github.io/llmesh/deploy/client/), [shim](https://thomasteoh.github.io/llmesh/deploy/shim/), [system services](https://thomasteoh.github.io/llmesh/deploy/services/), [upgrading](https://thomasteoh.github.io/llmesh/deploy/upgrading/) |
| Guides | [First request](https://thomasteoh.github.io/llmesh/guides/first-request/), [keys](https://thomasteoh.github.io/llmesh/guides/keys/), [aliases](https://thomasteoh.github.io/llmesh/guides/aliases/), [sharing](https://thomasteoh.github.io/llmesh/guides/sharing/), [access](https://thomasteoh.github.io/llmesh/guides/access/), [sign-in](https://thomasteoh.github.io/llmesh/guides/sign-in/), [optimization](https://thomasteoh.github.io/llmesh/guides/optimization/), [costs and budgets](https://thomasteoh.github.io/llmesh/guides/costs-and-budgets/), [performance](https://thomasteoh.github.io/llmesh/guides/performance/), [webhooks](https://thomasteoh.github.io/llmesh/guides/webhooks/) |
| Reference | [API](https://thomasteoh.github.io/llmesh/reference/api/), [errors](https://thomasteoh.github.io/llmesh/reference/errors/), [router config](https://thomasteoh.github.io/llmesh/reference/router-config/), [client config](https://thomasteoh.github.io/llmesh/reference/client-config/), [shim config](https://thomasteoh.github.io/llmesh/reference/shim-config/), [worker protocol](https://thomasteoh.github.io/llmesh/reference/protocol/), [metrics](https://thomasteoh.github.io/llmesh/reference/metrics/), [portal API](https://thomasteoh.github.io/llmesh/reference/portal-api/) |
| Development | [Development](https://thomasteoh.github.io/llmesh/development/) |

The portal has its own **Help** page for the people who use a router, written for the version that router runs. The config files with every option are [router/config.yaml.example](router/config.yaml.example), [client/config.yaml.example](client/config.yaml.example) and [shim/config.yaml.example](shim/config.yaml.example).

## Build and test

```bash
git clone https://github.com/thomasteoh/llmesh && cd llmesh
go build -o llmesh-router ./router/cmd/router
go build -o llmesh-client ./client/cmd/client
go build -o llmesh-shim ./shim/cmd/shim
go test ./...
```

`docker-compose.yml`, `docker-compose.client.yml` and `docker-compose.shim.yml` build and run the three images from source.

## Contributing

[CONTRIBUTING.md](CONTRIBUTING.md) covers development setup, tests and pull requests. Report vulnerabilities privately, as [SECURITY.md](SECURITY.md) describes, not in a public issue.

## Licence

[MIT](LICENSE)
