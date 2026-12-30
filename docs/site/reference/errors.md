# Errors

This page lists the errors callers get, by status, with the cause and what to do.

## Shape

The OpenAI endpoints, including `/v1/models`, answer:

```json
{"error": {"message": "invalid api key", "type": "invalid_request_error"}}
```

`code` is present only where the table below names one. The Anthropic endpoints answer:

```json
{"type": "error", "error": {"type": "authentication_error", "message": "invalid api key"}}
```

## By status

| Status | Type (OpenAI) | Message | Cause and remedy |
|---|---|---|---|
| 400 | `invalid_request_error` | Names the field | The body is not valid, or has something that cannot be converted. See [HTTP API](api.md). |
| 400 | `invalid_request_error`, code `unsupported_modality` | `model … does not support … input` | No client serves this model with image or audio input. |
| 400 | `context_length_exceeded`, same code | States both sizes | The estimated prompt is longer than the largest context window on offer. |
| 400 | `invalid_request_error` | `… (no worker for this model takes anthropic requests as sent)` | The request needs [native passthrough](../architecture/request-lifecycle.md#native-passthrough). |
| 400, 413, 422 | `invalid_request_error` | The backend's reason | The backend refused the request. |
| 401 | `invalid_request_error` | `invalid api key` | The key is missing, wrong, revoked or expired, or its owner is disabled. |
| 401 | `authentication_error` | `the API key was revoked, disabled or expired before the request could run` | The key was withdrawn while the request waited. |
| 403 | `permission_error` | `access to model … denied: …` | A policy or the key's scope forbids it. The text says which. |
| 405 | | `method not allowed` | `count_tokens` was called with another method than POST. |
| 413 | `invalid_request_error` | `request body too large` | Over `server.max_request_mb`. A proxy in front may have a lower limit and answer 413 in its own words. |
| 429 | `rate_limit_error` | `concurrency limit reached for your API key …` | The key has as many requests open as it may. |
| 429 | `insufficient_quota`, same code | `request refused: …` | A [budget](../guides/costs-and-budgets.md) is used up. `Retry-After` gives the seconds to its reset, except for a budget of 0. |
| 429 | `server_error` | `server busy, queue is full …` | `timeouts.queue_max_depth` is reached. |
| 429 | `rate_limit_error` | `the model's backend is overloaded or limiting requests, try again later` | The backend limits requests, and no other client could take over. Has `Retry-After` if the backend gave one. |
| 500 | `server_error` | `internal error` | A fault in the router. Its log has the details. |
| 502 | `worker_error` | `the worker could not complete the request`, or a reason | All attempts failed, or the failure could not be retried. |
| 502 | `worker_error` | `the answer does not follow the format set for …` | The alias checks answers, and none passed. |
| 502 | `worker_error` | `the router is shutting down, try again shortly` | Send it again. |
| 502 | `worker_error` | `request cancelled by an administrator` | Someone removed it from the queue in the portal. |
| 503 | `server_error` | `no worker available for model …` | No connected client serves the model for this key. The name may be misspelled. |
| 503 | `service_unavailable` | `request timed out waiting for a worker` | No sign of life within `timeouts.ttft_minutes`. |
| 503 | `service_unavailable` | `request timed out: the answer took longer than …` | Over `timeouts.batch_minutes`. Stream the request or raise the limit. |
| 503 | `service_unavailable` | `worker stopped responding` | Silence for `timeouts.activity_minutes` on every attempt. |
| 503, 529 | `service_unavailable` | `the model's backend is overloaded or limiting requests, try again later` | As for 429. |

A client can report a failure without an HTTP status, for example when it cannot reach its model server. The caller then gets a 502. So does the caller when the backend answers with a status that is not in this table, such as 500 or 404.

When the backend refuses the credentials of the client or shim, the caller gets a 502 without details, because the caller's own key is fine. The router's log has the reason.

## Anthropic error types

| Status | Type |
|---|---|
| 400 | `invalid_request_error` |
| 401 | `authentication_error` |
| 403 | `permission_error` |
| 404 | `not_found_error` |
| 413 | `request_too_large` |
| 429 | `rate_limit_error` |
| 503, 529 | `overloaded_error` |
| Others | `api_error` |

## Errors in a stream

Once the first event or `: ping` has gone out, the status is 200, and an error comes as an event.

**Chat completions** send an error object, then the usual end marker:

```
data: {"error":{"message":"worker stopped responding","type":"server_error"}}

data: [DONE]
```

**Responses** send a `response.failed` event. The code in its `error` is `invalid_prompt` for a refused request, `rate_limit_exceeded` for a limited backend, and `server_error` for anything else.

**Messages** send an `error` event:

```
event: error
data: {"type":"error","error":{"type":"api_error","message":"worker stopped responding"}}
```

A client library that looks only at the status misses these. Treat a stream that ends without its final event as failed.

## Which errors to retry

| Error | Retry |
|---|---|
| 400, 401, 403, 413, 422 | No, change the request or the key first |
| 429 `insufficient_quota` | After `Retry-After` |
| Other 429, 503, 529 | Yes, after `Retry-After` or with growing pauses |
| 502 | Yes, but the router has usually tried three times already |
| Error in a stream | Yes, from the beginning. The router cannot resume an answer. |

## Finding a failed request

The portal's [Performance page](../guides/performance.md) lists failed attempts with outcome, client and backend status. A request refused before it entered the queue, for example with a 401 or 403, does not appear there. Recent access denials are listed under Settings, Model access, for those who can see policies.

Errors from the client's [local API](client-config.md#local-api) have a different shape: `{"error": "text"}`.
