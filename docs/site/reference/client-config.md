# Client configuration

This page lists the flags and configuration fields of `llmesh-client`, what it detects by itself, and its local API.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-config` | `/config.yaml` | Path of the configuration file |
| `-version` | | Print the version and exit |

The client reads the file once, at start. It does not expand environment variables.

## Example

```yaml
router_url: "wss://llmesh.example.com/ws/client"
router_token: "ct-yourname-yourtoken"
models:
  - endpoint: "http://127.0.0.1:8080"
```

## Fields

| Field | Default | Meaning |
|---|---|---|
| `router_url` | Required | Address of the router, with `ws`, `wss`, `http` or `https`. `/ws/client` is added if there is no path. |
| `router_token` | Required | The client token |
| `max_concurrent` | Detected | Jobs at a time in total |
| `models` | | List of [models](#models) |
| `shutdown_drain` | `60s` | How long jobs may finish after a stop signal; `0s` hands them back at once |
| `local_api_addr` | Off | Listen address of the [local API](#local-api) |
| `local_api_token` | None | Token the local API requires |
| `metrics_addr` | Off | Listen address for [expvar figures](metrics.md#client-and-shim) |
| `router_activity_timeout` | | The router's activity timeout, if it was set below the default. The client reports in at half this time, at most every 60 seconds. |

Durations are written like `90s` or `5m`.

## Models

| Field | Default | Meaning |
|---|---|---|
| `endpoint` | Required | Base address of a server with the OpenAI chat API. A trailing `/v1` is accepted. |
| `name` | Detected | Name to offer the model under |
| `context_size` | Detected | Context window in tokens |
| `max_concurrent` | Detected | Jobs at a time for this model |
| `modalities` | Detected | Input besides text: `vision`, `audio` |
| `api_key` | None | Sent as `Authorization: Bearer` to the endpoint |
| `headers` | None | More headers for the endpoint. They override others, including `Authorization`. |
| `chat_template` | None | Sent with every request, for servers that accept one per request, such as vLLM. llama.cpp ignores it. |

## Detection

| Value | Source |
|---|---|
| Name | The first model in `/v1/models` |
| Context window | llama.cpp's `/props`, or `meta.n_ctx`, `max_model_len` or `context_length` in `/v1/models` |
| Slots | llama.cpp's `/props`, added up over the different endpoints. Without a figure, 1. |
| Images, audio | llama.cpp's `/props` |

A server that is not llama.cpp usually needs `max_concurrent`, or it gets one job at a time. If it reports no context window, set `context_size`. Otherwise the router cannot refuse prompts that are too long, and sends them to be refused by the server.

The checks repeat every 15 seconds. [Failures and recovery](../architecture/reliability.md#backend-health) says when a model is withdrawn.

## Local API

With `local_api_addr` set, programs on the machine can use its models without going through the router, while the machine keeps serving the router.

| Endpoint | Does |
|---|---|
| `POST /v1/chat/completions` | Passes the request to the endpoint that serves the model, and the answer back, unchanged |
| `GET /v1/models` | Lists the configured models |

Local requests use the same slots as jobs from the router and go first: a local request takes the next free slot, and the router is told to send less. Jobs already running are not stopped.

| Rule | Otherwise |
|---|---|
| Body at most 10 MiB | 413 |
| `Content-Type: application/json` | 415 |
| No `Origin` header, so that web pages cannot call it | 403 |
| With a token: `Authorization: Bearer` matches | 401 |
| Without a token: the `Host` is `localhost` or an IP address | 403 |
| The model is configured | 404 |
| The backend answers | 502 |

Errors have the form `{"error": "text"}`. Local requests appear in no usage or request log. Set a token if the address is not a loopback address.
