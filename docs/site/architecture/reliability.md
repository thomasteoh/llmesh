# Failures and recovery

This page says what the router does when a client, a backend, a caller or the router itself fails, and what the caller sees in each case.

--8<-- "states.svg"

## What the caller sees

| What happened | Non-streaming | Streaming, nothing sent yet | Streaming, output sent |
|---|---|---|---|
| No connected client serves the model | 503 at once | 503 at once | |
| Backend returned 400, 413 or 422 | Same status with the backend's reason | Same | Error event |
| Backend returned 429 or 529 | Tried on another client; if none, same status with `Retry-After` | Same | Error event |
| Backend refused the client's credentials (401, 403) | Retried, then 502 without details | Same | Error event |
| Other backend error, or connection failure | Retried, then 502 | Same | Error event |
| Client disconnected | Retried, then 502 | Same | Error event |
| Client fell silent for `activity_minutes` | Retried, then 503 | Error event | Error event |
| No sign of life within `ttft_minutes` of arriving | 503 | Error event | |
| Answer took longer than `batch_minutes` | 503, not retried | | |
| Lease ran out | 502, not retried | Same | Error event |
| Key revoked while the request waited | 401 | Same | |
| Router shutting down | 502 | Same | Error event |

"Nothing sent yet" includes keep-alive pings. Once a ping has gone out, the status is 200 and an error can only be an event, even if there was no output. With the default interval that is after 15 seconds.

[Errors](../reference/errors.md) has the exact bodies, types and codes.

## Retries

A failed attempt puts the request back in the queue if no output has reached the caller. It keeps its arrival time and so its place. An alias is resolved again. A request gets three attempts in total.

| Not retried | Why |
|---|---|
| 400, 413, 422 from the backend | The request itself is at fault |
| 429, 529 when no other client can run it | Trying the same account again would not help |
| Anything after output has been sent | The caller would get two beginnings |
| A stream that falls silent | The router cannot take back what it has announced |
| Batch time limit, expired lease | The work may still be running |

A job that a client hands back because its slots went to local requests does not count as an attempt.

A job can therefore run more than once. The first client may have finished work whose answer was lost. For text generation this costs only time and tokens. With server tools or a shim command that has side effects, those effects can happen twice.

## Timeouts

| Setting | Default | Counts from | On expiry |
|---|---|---|---|
| `timeouts.ttft_minutes` | 15 | The request entering the queue, or returning to it for a retry, until the first sign of life from a client | The request ends |
| `timeouts.activity_minutes` | 5 | The last chunk | Streams end; non-streaming requests are retried |
| `timeouts.batch_minutes` | 60 | The first sign of life, non-streaming only | The request ends |
| `timeouts.lease_minutes` | 20 | See below | The slot is reclaimed |

A client that is evaluating a long prompt sends an empty chunk at least every 60 seconds, which counts as a sign of life. The activity timeout therefore catches clients that have hung, not slow models.

The client and shim have limits of their own towards the backend:

| Limit | Client | Shim |
|---|---|---|
| Backend silent after its first output | 5 minutes | `idle_timeout`, 5 minutes |
| Backend silent before its first output | No fixed limit; `/health` is asked every 30 seconds and three failures in a row end the job | `idle_timeout` |
| Whole request | None | `timeout`, 30 minutes |

## Leases

Every running job has a lease, which protects a slot from being held for ever by a job that nobody finishes. It is 20 minutes from dispatch. For a stream that has produced output, and for a non-streaming job whose client reports in, it is renewed with every chunk.

A stream that has produced nothing keeps the original deadline, whatever the client reports. Set `lease_minutes` to at least `ttft_minutes` plus `activity_minutes`, and raise it for models that need longer than 20 minutes for a prompt.

The router looks for expired leases every 30 seconds. It cancels the job on the client, frees the slot and gives the caller a 502.

## When a client disappears

A closed connection is noticed at once. A machine that vanishes from the network is noticed when its pings stop: clients send one every 30 seconds, and the router gives up after 150 seconds without any traffic. Until then its models look available.

Jobs that had sent no output return to the queue. Jobs that had sent output end with an error.

The client reconnects by itself, waiting 1 second and doubling up to about a minute, with 20% of randomness so that a restarted router is not hit by all clients at once.

## Client shutdown

On SIGTERM or SIGINT, client and shim ask the router for no more jobs, finish what they have for up to `shutdown_drain` (60 seconds by default), and hand the rest back to run elsewhere. A second signal hands everything back at once. Handing back counts as an attempt, and a stream that has produced output cannot be handed back, so its caller gets an error.

A service manager must allow more time than `shutdown_drain` before it kills the process. The Compose files in the repository allow 90 seconds.

## Router shutdown

The router does not wait for running answers. On SIGTERM it stops the scheduler, fails every waiting and running request with "the router is shutting down, try again shortly", writes out buffered usage and timings, and exits. Callers that retry reach the new process. Clients reconnect to it by themselves.

If the router is killed without a signal, connections drop, and up to 30 seconds of usage and 5 seconds of request-log rows are lost.

## Backend health

`llmesh-client` watches the servers it was configured with:

- It asks each server's `/health` every 15 seconds. A 503 or a failed connection counts as not ready; any other answer, including a 404 from a server without that endpoint, counts as ready.
- After three misses it withdraws the server's models from the router, unless jobs are running on them. When the server answers again, it offers them again.
- After three different requests in a row have failed on a model, it withdraws the model for 30 seconds, doubling up to 10 minutes while failures continue. One success resets this. Errors that are the request's own fault do not count.
- The same checks pick up a changed context window or slot count, and a changed model name if the configuration does not fix one. Restarting llama.cpp with another model then needs no restart of the client.

The shim has no health checks. A broken upstream shows as failed requests.

## Limits against overload

| Limit | Default | Effect |
|---|---|---|
| Queue depth | None | 429 for new requests |
| Concurrency per key | None | 429 for new requests from that key |
| Request body | 8 MiB, at most 15 | 413 |
| WebSocket message | 16 MiB | A larger job or answer fails, and the connection stays up |
| Unread output of a slow caller | 2,048 chunks and 65,536 more | The request is cancelled after 15 seconds without progress |
