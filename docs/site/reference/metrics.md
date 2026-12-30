# Metrics and health

This page lists the Prometheus metrics, the health endpoint and the figures of client and shim. None of them needs a key.

## Prometheus metrics

`GET /metrics` on the router's port, in the Prometheus text format.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `llmrouter_requests_total` | gauge | | Requests accepted since start |
| `llmrouter_queue_depth` | gauge | | Requests waiting |
| `llmrouter_clients_connected` | gauge | | Connected clients |
| `llmrouter_slots_total` | gauge | | Slots of all connected clients |
| `llmrouter_jobs_inflight` | gauge | | Running jobs |
| `llmrouter_requests_rejected_too_large_total` | gauge | | Bodies refused with a 413 |
| `llmrouter_multimodal_requests_total` | gauge | | Requests with images or audio |
| `llmrouter_response_cache_hits_total` | gauge | | Answers from the response cache |
| `llmrouter_response_cache_misses_total` | gauge | | Look-ups without a match |
| `llmrouter_response_cache_bytes` | gauge | | Size of the response cache |
| `llmrouter_model_requests_total` | counter | `model` | Requests per model |
| `llmrouter_model_prompt_tokens_total` | counter | `model` | Prompt tokens |
| `llmrouter_model_completion_tokens_total` | counter | `model` | Completion tokens |
| `llmrouter_queue_wait_seconds` | summary | `model` | Wait in the queue |
| `llmrouter_ttft_seconds` | summary | `model` | From dispatch to the first token, streams only. The wait in the queue is not part of it. |
| `llmrouter_job_duration_seconds` | summary | `model` | From dispatch to the end of an attempt |
| `llmrouter_prompt_tokens_per_second` | summary | `model` | Prompt evaluation speed |
| `llmrouter_generated_tokens_per_second` | summary | `model` | Generation speed |

The metrics whose names end in `_total` without a `model` label only ever rise, although they are declared as gauges. `rate()` works on them.

All values are zero after a restart. `model` is the real model, never an alias.

### Summaries

Each summary has the quantiles 0.5, 0.95 and 0.99 and a `_count`, over the last 10 minutes. There is no `_sum`, so averages cannot be computed, and quantiles of several models cannot be combined. A model without a measurement in that time has no quantiles.

Durations and counts include failed attempts. A request with three attempts counts three times in `llmrouter_job_duration_seconds`.

### Examples

```promql
# Requests per minute and model
sum by (model) (rate(llmrouter_model_requests_total[5m])) * 60

# Share of slots in use
llmrouter_jobs_inflight / llmrouter_slots_total

# Models where one request in twenty waits more than 30 seconds
llmrouter_queue_wait_seconds{quantile="0.95"} > 30
```

## Health

`GET /health` answers 200 as long as the process runs.

| Field | Meaning |
|---|---|
| `status` | Always `ok` |
| `version` | Router version |
| `clients`, `queue_depth`, `active_jobs` | Current numbers |
| `upstreams` | Always empty, kept for older readers |
| `models` | One entry for each model |

`status` stays `ok` with no client connected. To check whether a model can be used, look at its entry:

| Field | Meaning |
|---|---|
| `model` | Name |
| `state` | `offline`, `idle`, `prompt_processing` or `decoding` |
| `clients` | Clients that serve it |
| `slots` | `total`, `busy`, `free` |
| `activity` | Jobs in `prompt_processing` and in `decoding` |
| `context_window`, `modalities` | As the clients report them |
| `totals` | `requests`, `prompt_tokens`, `completion_tokens` since start |
| `recent` | The same over `window_seconds`, and `p50`, `p95`, `p99` of `prompt_tokens_per_sec`, `gen_tokens_per_sec`, `ttft_ms`, `queue_ms`, `duration_ms`. Those without a measurement are absent. |

## Client and shim

With `metrics_addr` set, client and shim serve Go's expvar JSON at `/debug/vars` on that address, without authentication. The document also has expvar's standard entries `memstats` and `cmdline`.

| Client | Shim | Meaning |
|---|---|---|
| `llmclient_active_jobs` | `llmshim_active_jobs` | Running jobs |
| `llmclient_jobs_done` | `llmshim_jobs_done` | Jobs finished since start |
| `llmclient_jobs_errors` | `llmshim_jobs_errors` | Jobs failed |
| `llmclient_tokens_total` | `llmshim_tokens` | Tokens generated |
| `llmclient_reconnects` | `llmshim_reconnects` | Connections made again |
| `llmclient_connected` | | Whether the router is connected |
| `llmclient_uptime_seconds` | | Time since start |

## Longer history

The metrics above start again with every restart. The portal's [Performance page](../guides/performance.md) reads the request log in the database instead, and the [portal API](portal-api.md#figures) returns the same figures to scripts.

## Logs

The router logs to standard error in `key=value` form. The last 500 lines of each category (`router`, `api`, `hub`, `scheduler`, `admin` and others) are also kept in memory and shown in the portal. Every line about a request has its `request_id`.

### The line for each attempt

When an attempt ends, however it ends, the router logs one line with the message `hub: attempt finished`. It is the line to collect if you want timings in a log system:

```
level=INFO msg="hub: attempt finished" request_id=16d0cdf6-… attempt=1 outcome=ok model=qwen3-30b-a3b client=alice/workstation running=2 queue_ms=12 run_ms=8450 ttft_ms=610 prompt_tok_per_sec=930 gen_tok_per_sec=41.5 prompt_tokens=2100 cached_tokens=1536 completion_tokens=325
```

| Field | Meaning | Present |
|---|---|---|
| `request_id` | The request | Always |
| `attempt` | 1 for the first attempt | Always |
| `outcome` | `ok`, `error`, `limited`, `lost`, `timeout` or `stopped`, as in the [request list](portal-api.md#requests_1) | Always |
| `model`, `client` | The real model, and the client that ran it | Always |
| `running` | Jobs on the client when the attempt started, this one included | Always |
| `queue_ms` | From queueing to dispatch. For a retry this includes the attempts before it. | Always |
| `run_ms` | From dispatch to the end | Always |
| `ttft_ms` | From dispatch to the first token | Streams that produced output |
| `prompt_tok_per_sec`, `gen_tok_per_sec` | Prompt evaluation and generation speed | If measured |
| `prompt_tokens`, `cached_tokens`, `completion_tokens` | Token counts | If the backend reported usage |
| `status` | HTTP status from the backend | Failed attempts for which there was one |

The line does not name the caller. The [request log](../architecture/data.md#request-log) in the database has the same figures with the owner and key.
