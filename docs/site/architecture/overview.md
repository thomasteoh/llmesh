# Parts and packages

This page says which program and which Go package is responsible for what, what state each holds, and how they are connected.

--8<-- "parts.svg"

## Connections

| From | To | Protocol | Authenticated by |
|---|---|---|---|
| Caller | Router `/v1/*` | HTTP, with SSE for streams | API key (`sk-…`) |
| Browser | Router `/portal/` | HTTP | Session cookie |
| Script | Router `/portal/…` | HTTP | Portal token (`pt-…`) |
| Client or shim | Router `/ws/client` | WebSocket, JSON text frames | Client token (`ct-…`) |
| Client | Model server | HTTP, OpenAI chat format | Optional key or headers in the client's config |
| Shim | Hosted API or command | HTTP in OpenAI or Anthropic format, or a process | Credentials in the shim's config |

The router opens no connections to clients. It does open some of its own: to identity providers for sign-in, to an SMTP server for email links, and to webhook addresses, each only when configured.

## Router

One process serves everything on one port, 53002 by default.

| Package | Responsibility |
|---|---|
| `router/cmd/router` | Reads flags and config, wires the parts together, shuts them down |
| `router/internal/api` | The `/v1/*` endpoints: admission checks, waiting, streaming, error formats |
| `router/internal/translate` | Conversion between the three request formats and the internal one |
| `router/internal/queue` | The queue of waiting requests, in memory |
| `router/internal/scheduler` | Pairs waiting requests with clients that have room |
| `router/internal/hub` | Client connections, running jobs, leases, retries |
| `router/internal/correlation` | Passes chunks from a client to the HTTP handler that waits for them |
| `router/internal/dedup`, `respcache` | Coalescing of identical requests, and the response cache |
| `router/internal/reqopt` | Shortening and cleaning of prompts |
| `router/internal/behaviour` | Instructions, settings and answer formats set on an alias |
| `router/internal/authz` | Decides who may do what. No database and no network. |
| `router/internal/admin` | The portal, the state database, sign-in, budgets, webhooks |
| `router/internal/stats`, `latency`, `health` | `/metrics` and `/health` |

`pkg/types` holds the message and request types that router, client and shim share. `pkg/wsclient` is the connection code of client and shim, and `pkg/upstream` how they read a backend's answers and errors.

## Client and shim

Both are the same kind of worker to the router: they connect with a client token, register models and a number of slots, and run jobs. They differ in what is behind them.

| | `llmesh-client` | `llmesh-shim` |
|---|---|---|
| Runs jobs on | A server with an OpenAI-compatible chat endpoint | A hosted API, or a shell command per request |
| Model names | Read from the server, or configured | Configured |
| Context window, input types, slots | Read from the server where it reports them, or configured | Configured context window and slots; input types stay unknown |
| Health checks | Every 15 seconds | None |
| Timing figures | From the backend, when it reports them | Measured by the router |
| Extra | [Local API](../reference/client-config.md#local-api) on the client's machine | [Native passthrough](request-lifecycle.md#native-passthrough) to Anthropic-format APIs |

Neither writes state to disk.

## Where state lives

| State | Kept in | Survives a restart |
|---|---|---|
| Users, keys, settings, usage, timings | SQLite file | Yes |
| Waiting and running requests, with their prompts | Router memory | No |
| Connected clients, their models and load | Router memory | No; clients reconnect and register again |
| Prompt-cache records used for [affinity](scheduling.md#prompt-cache-affinity) | Router memory, as hashes | No |
| Cached answers, if the response cache is on | Router memory | No |
| Recent log lines, 500 per category | Router memory, and all lines on stderr | Only what stderr is written to |

[Stored data](data.md) lists the tables and how long rows are kept.

## Slots

A slot is room for one job. A client offers `max_concurrent` slots in total and can limit each model below that. Unless configured, `llmesh-client` adds up the slots that its llama.cpp servers report, with one slot as the minimum. The shim offers four.

The router counts a job against its client from the moment it sends it until the client reports the end, the job is cancelled, or its [lease](reliability.md#leases) runs out. Requests to a client's local API are counted too.
