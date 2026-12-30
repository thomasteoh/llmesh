# Client protocol

This page specifies the WebSocket protocol between the router and its clients. `llmesh-client` and `llmesh-shim` both speak it, and it is what another client would have to implement. The types are in [`pkg/types/types.go`](https://github.com/thomasteoh/llmesh/blob/main/pkg/types/types.go).

The protocol has no version number. New messages are announced by feature names in `registered`, and both sides ignore messages and fields they do not know.

## Connection

The client opens a WebSocket at `/ws/client` with the header `Authorization: Bearer ct-…`.

| Response | Cause |
|---|---|
| 101 | Accepted |
| 401 | The token is unknown or revoked, or its owner is disabled |
| 403 | The request has an `Origin` header that does not match the host |

Messages are JSON objects in text frames, at most 16 MiB in either direction. Each has a `type`. Several connections may use the same token; each has its own slots.

| Timer | Value |
|---|---|
| Client pings | Every 30 seconds |
| Client gives up without any traffic | 60 seconds |
| Router gives up without any traffic | 150 seconds |
| Reconnect | After 1 second, doubling to about 60, with 20% of randomness |

## Order of messages

1. The client sends `register`. The router answers `registered`.
2. The router sends `job` messages, never more at a time than the client has announced.
3. For each job the client sends any number of `chunk` messages. The last has `done: true`. Alternatively it ends the job with `error` or `release`.
4. The client can send `register` again at any time. The new list of models replaces the old one, and running jobs continue.
5. Before it stops, the client sends `draining`, finishes or releases its jobs, and closes.

## Client to router

### register

| Field | Meaning |
|---|---|
| `models` | List of models, at most 256 |
| `models[].name` | Name that callers ask for |
| `models[].context_size` | Context window in tokens; 0 or absent means unknown |
| `models[].context_train` | Context length the model was trained with |
| `models[].modalities` | Input types, such as `["text", "vision"]`; absent means unknown |
| `models[].native` | List of API formats the model takes unconverted; `["anthropic"]` is the only one there is |
| `models[].max_concurrent` | Limit for this model; 0 or absent means none |
| `max_concurrent` | Jobs at a time in total |
| `version` | Program version, for display |
| `kind` | `llama.cpp` or `shim`, for display |

### chunk

| Field | Meaning |
|---|---|
| `request_id` | The job |
| `delta` | Answer text |
| `reasoning_delta` | Reasoning text |
| `tool_calls_delta` | Tool calls in OpenAI's streaming form |
| `done` | True on the last chunk |
| `finish_reason` | `stop`, `length` or `tool_calls`, with `done` |
| `usage` | `prompt_tokens`, `completion_tokens`, `total_tokens`, `cache_read_tokens`, `cache_creation_tokens`, and `timings` with `prompt_n`, `prompt_ms`, `predicted_n`, `predicted_ms` |
| `native` | Raw upstream events in SSE form, for a stream from a native body. The fields above still describe the same output. |
| `native_body` | The raw upstream response, for a non-streaming native request |

A non-streaming job may put everything into one chunk with `done: true`. A chunk without content is a sign of life. Send one at least every 60 seconds while the backend is silent, or the router's [timeouts](../architecture/reliability.md#timeouts) end the job.

### error

| Field | Meaning |
|---|---|
| `request_id` | The job |
| `message` | The reason, at most 500 bytes from the backend |
| `final` | True if trying again would not help |
| `status` | HTTP status from the backend, if there was one |
| `retry_after` | Seconds, if the backend gave them |

[Retries](../architecture/reliability.md#retries) describes what the router does with these.

### release

Hands a job back without an answer. `reason` is `client_shutdown`, `client_busy`, `model_failed` or `timeout`. If no output was sent, the router queues the job again, and the attempt counts, except for `client_busy` while the client reports local load.

### local_busy

`slots` is the number of slots taken by requests from outside the router, such as the client's local API. The router sends correspondingly fewer jobs.

### draining

The client wants no more jobs. Those running continue.

## Router to client

### registered

`features` lists what the router understands beyond the basic messages: `local_busy` and `drain`. `llmesh-client` and `llmesh-shim` send `local_busy` and `draining` only to a router that lists the feature. When they stop on any other router, they hand their jobs back at once.

### job

`request` holds the request in the router's internal form.

| Field | Meaning |
|---|---|
| `id` | Request ID, to be repeated in every message about the job |
| `model` | Model to run, one that the client registered |
| `messages` | Messages in OpenAI chat form |
| `max_tokens`, `temperature`, `top_p`, `stop`, `stream`, `tools`, `tool_choice` | As in the OpenAI chat API |
| `params` | Other settings to pass on, such as `response_format` or `seed` |
| `native` | The caller's own request, for a model registered as native: `format`, `body` and `beta`, the values of `anthropic-beta`. The job then has no converted messages. |
| `source_fmt` | Format of the caller's request |
| `modalities` | Input types besides text in the request |
| `requested_model` | Name the caller used, if it was an alias |
| `priority`, `word_count`, `enqueued_at`, `attempts` | For information |

The owner, key label and permitted models are removed before the job is sent.

### cancel

The job named by `request_id` is no longer wanted. Stop the work and send nothing more for it. The router drops chunks for jobs that the client no longer holds and answers them with another `cancel`.

## Rules for the router's side

- A job that does not fit into 16 MiB fails with a 413 to the caller. The connection stays.
- An outgoing buffer holds 64 messages per client. If it is full, the job goes back into the queue.
- `finish_reason` is cut to 64 bytes.
- `native` output is accepted only for a job that was sent with a native body.
