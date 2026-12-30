# Router configuration

This page lists the router's command-line flags and every field of its `config.yaml`. Accounts, keys, aliases, access, budgets, prices, sign-in and mail are not in this file. They are set in the portal and stored in the database.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-config` | `/config.yaml` | Path of the configuration file |
| `-state` | `/state.json` | Path of the state database. A path ending in `.json` is changed to `.db`, and a file from old versions at that path is imported once. |

The router reads the file once, at start. It does not expand environment variables and ignores fields it does not know, so a misspelled field has no effect and gives no warning.

## Example

```yaml
name: "llmesh"
host: "llmesh.example.com"
server:
  port: 53002
  trust_proxy_headers: true
timeouts:
  lease_minutes: 30
request_log:
  keep_days: 14
```

## Fields

| Field | Default | Meaning |
|---|---|---|
| `name` | `llmesh` | Name shown in the portal |
| `host` | From the request | Public host name, used in setup instructions. The portal's Settings, General overrides it. Links in emails never use the address of the request, so they need one of the two. |
| `server.port` | 53002 | Port to listen on, on all addresses |
| `server.trust_proxy_headers` | false | Take the caller's address, scheme and host from `X-Forwarded-For`, `-Proto` and `-Host`. Set it only behind a proxy that sets them; otherwise callers can invent them. |
| `server.trusted_proxy_hops` | 1 | Number of proxies in a row that add to `X-Forwarded-For` |
| `server.max_request_mb` | 8 | Largest request body in MiB, at most 15 |
| `timeouts.ttft_minutes` | 15 | From queueing until the first sign of life from a client |
| `timeouts.activity_minutes` | 5 | Longest silence after that |
| `timeouts.batch_minutes` | 60 | Longest time for one non-streaming answer |
| `timeouts.lease_minutes` | 20 | When the slot of an unfinished job is reclaimed |
| `timeouts.keep_alive_seconds` | 15 | Interval of `: ping` comments to streaming callers |
| `timeouts.queue_max_depth` | 0 | Requests that may wait before new ones get a 429; 0 means no limit |
| `request_log.keep_days` | 30 | Days to keep timings of single requests; 0 keeps none |

All numbers are whole. A timeout of 0 or less means its default. [Failures and recovery](../architecture/reliability.md#timeouts) explains how the timeouts work together.

## Choosing timeouts

- Keep `lease_minutes` at or above `ttft_minutes` plus `activity_minutes`.
- If a model needs more than 20 minutes to evaluate a prompt, raise `lease_minutes` above that time. A stream without output is not extended.
- If a proxy in front closes connections after a minute of silence, that does not affect streams, which get a ping every 15 seconds. It does cut off non-streaming requests, for which the proxy's own read timeout has to be raised.
