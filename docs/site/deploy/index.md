# Deploy

This page decides what to run on which machine, which ports to open and in what order to set things up. The pages after it give the commands.

## What runs where

| Program | Runs on | Needs |
|---|---|---|
| `llmesh-router` | One host that callers and workers can reach | A directory it can write to, and normally a reverse proxy that terminates TLS |
| `llmesh-client` | Each machine that runs a model server | An OpenAI-compatible HTTP server it can reach, such as `llama-server` |
| `llmesh-shim` | Any host with outbound access, including the router's own | API keys for the hosted APIs it calls, or the programs its command adapters run |

One router is the smallest deployment that starts. It answers requests only after a client or a shim connects and offers a model.

Run one router. Queue, scheduler and connections live in its memory and its state in a local SQLite file, so two routers cannot share the work.

## Choose between client and shim

Both hold the same kind of WebSocket connection, use the same kind of token and appear on the **Clients** page.

| | Client | Shim |
|---|---|---|
| Backend | OpenAI-compatible server, usually on the same machine | OpenAI or Anthropic API over HTTP, or a command |
| Checks the backend | Every 15 seconds. Withdraws a model whose server is down | No. Always offers every configured model |
| Withdraws a failing model | Yes, after three failed requests in a row | No |
| Model names, context size, slots | Read from the backend where it reports them | Taken from the config file |
| Anthropic format to the backend | No, requests are converted to OpenAI format | Yes, with `format: anthropic` |
| Local API on the machine | Optional | No |

Use the client for a model server you run. Use the shim for an API somebody else runs, or for a program with no HTTP API. One machine can run both, each with its own token.

## Ports and directions

| From | To | Port | Protocol |
|---|---|---|---|
| API callers and browsers | Reverse proxy | 443 | HTTPS |
| Clients and shims | Reverse proxy | 443 | WebSocket over TLS, path `/ws/client` |
| Reverse proxy | Router | 53002 | HTTP and WebSocket |
| Client | Model server | the server's own | HTTP |
| Shim | Hosted API | 443 | HTTPS |
| Router | Webhook receivers, identity provider, SMTP relay | as configured | Outbound, only if used |

Clients and shims open the connection, and the router sends work down it. A machine with a GPU therefore needs no inbound port, no fixed address and no port forwarding. The router listens for plain HTTP only and has no TLS setting of its own.

These listeners are off unless configured: `local_api_addr` on the client, and `metrics_addr` on the client and the shim.

## Sizing

The router does no inference. Its use of memory follows the number of requests waiting or running, the size of their bodies and the options that are on.

- An idle router with one client used about 10 MB of resident memory in a test on Linux x86-64. Allow 64 MB or more under load.
- The response cache, off by default, may hold up to 64 MB of answers. The limit is a setting.
- Each request body may be up to 8 MiB by default, and waits in memory while it is queued.
- The request log grows to at most 500,000 rows, about 150 MB on disk. Hourly usage and speed figures are kept for 90 days.

The client and shim proxy text between two connections and need little. Size the machine for the model server.

## Order of steps

1. [Start the router](router.md) and create the first account before anyone else can reach it.
2. Put TLS in front of it and set the proxy options.
3. Create a client token in the portal and [start a client](client.md) or [a shim](shim.md).
4. Create an API key and [send a request](../guides/first-request.md).
5. Make the processes [start at boot](services.md).
6. Set up a [backup of the state database](router.md#back-up-and-restore).

## Check it

`/health` on the router needs no key. After step 3, `clients` is at least 1 and `models` lists what is offered:

```bash
curl -s http://127.0.0.1:53002/health
```

`/health` and `/metrics` answer anyone who can reach the router, and both name the models it serves. Block them at the proxy if the router is on the internet. The [router page](router.md#reverse-proxy-and-tls) shows how.
