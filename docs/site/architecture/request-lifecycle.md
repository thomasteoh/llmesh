# Life of a request

This page follows a request from the HTTP call to the last byte of the answer: which checks run and in what order, how the three API formats are converted, and when conversion is skipped.

--8<-- "sequence.svg"

## Admission

The API handler runs these checks in order and stops at the first that fails. Nothing is queued until all have passed.

| Step | Check | Refused with |
|---|---|---|
| 1 | The key exists, has not expired, and its owner is not disabled | 401 |
| 2 | The key is below its concurrency limit, if it has one | 429 |
| 3 | The body is within `server.max_request_mb` (8 MiB by default) | 413 |
| 4 | The body is valid and can be converted | 400 |
| 5 | A connected client serves the model or alias | 503 |
| 6 | Access rules and the key's scope allow at least one of the models | 403 |
| 7 | The key's and its owner's [budgets](../guides/costs-and-budgets.md) are not used up | 429, code `insufficient_quota` |
| 8 | The request fits the alias's behaviour, if it has one | 400 |
| 9 | A native-only request has a client that takes native requests | 400 |
| 10 | A client accepts the images or audio in the request | 400, code `unsupported_modality` |
| 11 | The estimated prompt fits the largest context window on offer | 400, code `context_length_exceeded` |
| 12 | The key is still below its concurrency limit, now taking a place | 429 |
| 13 | The queue is below `timeouts.queue_max_depth`, if set | 429 |

If only some of an alias's models pass steps 6 and 7, the request carries on with those. Between steps 12 and 13 the request may be answered from the [response cache](../guides/optimization.md) or joined to an identical one that is already running, if those options are on.

A key's place under its concurrency limit covers waiting as well as running. It is given back when the response ends.

## Token estimates

The router has no tokenizer. For step 11 and for scheduling it estimates four tokens for every three words, where a word is whitespace-separated text or eight bytes, whichever gives more. Text in dense scripts such as Chinese or Thai counts by character. An image or video counts as 600 words and audio as 400.

Step 11 looks at the prompt alone, not `max_tokens`. It refuses a request only when every client that serves the model reports its context window. If one does not, the request goes through and the backend decides.

## Conversion

The router converts every request into one internal form, close to the OpenAI chat format, and converts the answer back into the caller's format.

| Internal | OpenAI chat | Responses | Anthropic Messages |
|---|---|---|---|
| Messages | `messages`; `developer` becomes `system` | `instructions` and `input` items | `system` and `messages` |
| Answer length | `max_tokens` or `max_completion_tokens` | `max_output_tokens` | `max_tokens` |
| Tools | `tools` | `tools` of type `function` | `tools` with an `input_schema` |
| Tool calls and results | `tool_calls`, role `tool` | `function_call`, `function_call_output` | `tool_use`, `tool_result` |
| Reasoning text | `reasoning_content` | A `reasoning` item | A `thinking` block with an empty signature |
| Answer format | `response_format` | `text.format` | `output_config.format` |
| End of answer: finished | `stop` | `completed` | `end_turn` |
| End of answer: length | `length` | `incomplete`, `max_output_tokens` | `max_tokens` |
| End of answer: tool call | `tool_calls` | `completed` | `tool_use` |

Some of what a format can express has no internal form. The [HTTP API reference](../reference/api.md) lists, per endpoint, which fields are used, which are dropped, and which get a 400. The main losses are:

- Anthropic `cache_control` markers, thinking signatures and `budget_tokens` are dropped.
- Anthropic document blocks and server tools cannot be converted, and need [native passthrough](#native-passthrough).
- `n`, `logprobs` and unknown OpenAI fields are dropped without an error.

A body that names a field twice, or has two fields whose names differ only by case, is refused, because two JSON parsers could read it differently.

### Conversion in the worker

`llmesh-client` sends jobs on in the OpenAI chat format, with `cache_prompt` on so that llama.cpp keeps the prompt cached, and asks for usage figures at the end of a stream. The shim does the same for `format: openai`, or builds an Anthropic Messages request for `format: anthropic`. For the latter it adds prompt-cache breakpoints of its own on the last tool, the system prompt and the last message.

## Native passthrough

A shim model with `format: anthropic` and `native: true` takes requests in the form the caller sent them. A request to `/v1/messages` that is scheduled on such a model skips conversion both ways:

- The shim sends the caller's body, with the model name, `stream` and its own credentials set, and passes on the caller's `anthropic-beta` values. Top-level fields that are not on [the shim's list](../reference/shim-config.md#native-fields) are left out.
- The caller receives the upstream's events or body unchanged, including `cache_control` effects, thinking signatures, citations and the upstream's own model name.

The router decides this per attempt. If an alias has both native and ordinary models, a request that can be converted may run on either. A request that cannot be converted waits for a native model. An alias with behaviour always converts, so it refuses requests that only a native model could run.

The router cannot estimate the length of content it cannot convert, so it does not check such a request against the context window. The upstream applies its own limit.

## Queue and dispatch

The queue is in memory. The scheduler looks at it whenever a request arrives or a client gains room, and every 5 seconds in any case. It picks a client and a request together; [Scheduling](scheduling.md) has the rules. An alias is resolved to one of its models at that moment, not when the request arrives.

Before it sends the job, the router checks that the key is still valid. A key revoked while its request waited gets a 401.

The job carries the messages, tools and settings. It does not carry the caller's identity: the owner, key label and list of permitted models are removed first.

## Streaming

The response headers go out with the first thing the router writes. While there is nothing else to send, waiting time included, that is an SSE comment, `: ping`, every `timeouts.keep_alive_seconds` (15 by default). It stops proxies from closing a quiet connection.

This has a consequence for error handling. **After the first ping or event, the status is already 200**, and any later failure arrives as an event in the stream. An error from a worker before that is sent as an ordinary HTTP error.

If a caller reads slowly, the router buffers up to 2,048 chunks and then up to 65,536 more. A caller that makes no progress for 15 seconds beyond that has its request cancelled.

## Non-streaming

The router waits for the complete answer and sends it as one JSON body. The client keeps reporting in while the backend works, so the router can tell a slow answer from a dead client. A very long answer is limited by `timeouts.batch_minutes`, 60 by default, counted from the first sign of life.

## When the caller disconnects

A waiting request is taken out of the queue. A running one is cancelled: the router tells the client, which closes its connection to the backend or kills its command, and the slot is free. Tokens generated up to then are still counted, from an estimate if the backend has not reported them.

If identical requests had been joined to this one, it keeps running for them.

## Usage

The backend's token counts are used when it reports them. Otherwise the router estimates them from the length of the text. A request answered from the response cache, or joined to one already running, counts zero tokens.

Each attempt is written to the request log with its timings and outcome. [Stored data](data.md#request-log) lists the columns.

## Model names in answers

A converted answer names the model as the caller asked for it, so a request to an alias gets the alias back. `/metrics`, `/health` and the portal use the real model name. A native answer has whatever name the upstream wrote.
