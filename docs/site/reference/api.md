# HTTP API

This page lists every endpoint callers use, how to authenticate, and for each request format which fields the router uses, drops or refuses.

## Endpoints

| Path | Method | Format | Key needed |
|---|---|---|---|
| `/v1/chat/completions` | POST | OpenAI chat completions | Yes |
| `/v1/responses` | POST | OpenAI Responses | Yes |
| `/v1/messages` | POST | Anthropic Messages | Yes |
| `/v1/messages/count_tokens` | POST | Anthropic token count | Yes |
| `/v1/models` | GET | OpenAI model list | Yes |
| `/v1/models/slots` | GET | llmesh | Yes |
| `/health` | GET | llmesh, see [Metrics and health](metrics.md#health) | No |
| `/metrics` | GET | Prometheus, see [Metrics and health](metrics.md) | No |
| `/downloads/` | GET | Client and shim programs in the image | No |
| `/ws/client` | GET, upgrade | [Client protocol](protocol.md) | Client token |
| `/portal/` | | The portal and its [API](portal-api.md) | Session or portal token |

`/` redirects to `/portal/`, and paths under the former prefix `/admin` redirect to the same path under `/portal`. Any other path is a 404. There is no `/v1/embeddings`, `/v1/completions` or `/v1/images`.

## Authentication

Send an API key in either header. If both are present, `Authorization` counts.

```
Authorization: Bearer sk-yourname-...
x-api-key: sk-yourname-...
```

Every `/v1/` endpoint accepts both, whatever its format. A missing, unknown, expired or disabled key gets a 401 with `invalid api key`.

## Headers

| Request header | Effect |
|---|---|
| `anthropic-beta` | Passed on with [native passthrough](../architecture/request-lifecycle.md#native-passthrough), otherwise ignored |
| `anthropic-version` | Ignored. The shim sends `2023-06-01`. |
| `Cache-Control: no-store` | The answer is neither taken from nor put into the response cache |
| `Cache-Control: no-cache` | The answer is not taken from the response cache, but the new one may be kept |
| `Cache-Control: max-age=N` | A cached answer may be used if it is at most N seconds old, even for requests with a temperature above 0 |

| Response header | When |
|---|---|
| `X-Cache: HIT` or `MISS` | The response cache was consulted. A hit also has `Age`, in seconds. |
| `Retry-After` | Some 429, 503 and 529 responses, in seconds |

The `Cache-Control` rows apply only while the response cache is on, which it is not by default. Without one of these headers, it is used for requests with `temperature` 0 only.

There is no request-ID header. The `id` in the answer is the request ID that the portal's request log and the router's own log use. The exception is a native answer, which has the upstream's `id`.

## Model names

| Form | Meaning |
|---|---|
| `qwen3-30b-a3b` | A model by its exact name |
| `fast` | An [alias](../guides/aliases.md) |
| `any` | Any model the key may use |
| `qwen3-30b-a3b@workstation` | That model on one client |
| `qwen3-30b-a3b@alice/workstation` | The same, with the client's owner, needed if the short name is ambiguous |

An alias works before the `@` too.

## Chat completions

`POST /v1/chat/completions`

| Field | Handling |
|---|---|
| `model` | See [Model names](#model-names) |
| `messages` | Roles `system`, `developer` (sent on as `system`), `user`, `assistant`, `tool`. Content is a string or a list of parts, images and audio included. `tool_calls`, `tool_call_id`, `name` and `reasoning_content` are kept. |
| `max_tokens`, `max_completion_tokens` | Longest answer |
| `temperature`, `top_p`, `stop` | Passed on |
| `stream` | Server-sent events if true |
| `tools`, `tool_choice`, `parallel_tool_calls` | Passed on |
| `response_format`, `json_schema`, `grammar` | Passed on |
| `seed`, `frequency_penalty`, `presence_penalty`, `logit_bias`, `reasoning_effort` | Passed on |
| `top_k`, `min_p`, `typical_p`, `repeat_penalty`, `chat_template_kwargs` | Passed on; the shim leaves them out for api.openai.com |
| Everything else, such as `n`, `logprobs`, `user`, `stream_options` | Dropped without an error |

"Passed on" means that the backend receives the field. Whether it honours it is up to the backend.

In a stream, the last chunk before `data: [DONE]` carries `finish_reason` and `usage`, whether or not the caller asked for usage. Cached tokens appear in `usage.prompt_tokens_details.cached_tokens` when there are any. Reasoning text is in `reasoning_content`.

## Responses

`POST /v1/responses`

| Field | Handling |
|---|---|
| `model`, `stream`, `temperature`, `top_p` | As above |
| `input` | A string, or items of type `message`, `function_call`, `function_call_output` and `reasoning` |
| `instructions` | Becomes the system message, before any system messages in `input` |
| `max_output_tokens` | Longest answer |
| `tools` | Type `function` only; others get a 400 |
| `tool_choice`, `parallel_tool_calls` | Passed on |
| `text.format` | `text`, `json_object` or `json_schema` |
| `reasoning.effort` | Passed on as `reasoning_effort` |
| `previous_response_id`, `conversation` | 400, because the router stores no conversations |
| `input_image` with `file_id`, `input_file`, `input_audio` | 400 |
| `store`, `include`, `metadata`, `truncation` and others | Dropped without an error |

The response object has fixed values where the router keeps nothing: `tools` is empty, `tool_choice` is `auto` and `parallel_tool_calls` is true, whatever was sent.

## Messages

`POST /v1/messages`

| Field | Handling |
|---|---|
| `model`, `stream`, `temperature`, `top_p`, `top_k`, `stop_sequences` | Passed on |
| `max_tokens` | Longest answer. Unlike Anthropic's API, not required. |
| `system` | String or text blocks |
| `messages` | Blocks `text`, `image` (base64 or URL), `tool_use`, `tool_result`, `thinking` |
| `tools` | Tools with an `input_schema` |
| `tool_choice` | `auto`, `any`, `none`, `tool`, and `disable_parallel_tool_use` |
| `thinking` | On or off is passed on as `chat_template_kwargs.enable_thinking`. The token budget is dropped. |
| `output_config.format`, `output_format` | JSON schema; ignored if the request has tools |
| `cache_control`, `metadata`, `service_tier` and others | Dropped without an error |
| Document and other blocks, server tools | Need a [native](../architecture/request-lifecycle.md#native-passthrough) model, otherwise 400 |

Details of the conversion:

- Images inside a `tool_result` move to a user turn after it, since the OpenAI format has no place for them there.
- A `tool_result` with `is_error` gets the prefix `Error: `, unless its text already starts with "error".
- A `redacted_thinking` block is dropped.
- `thinking` blocks in an answer have an empty signature. The router accepts them back in later turns; Anthropic's own API would not.
- `input_tokens` leaves out cached tokens, which are in `cache_read_input_tokens`.
- In a stream, `message_start` has zero usage and `message_delta` at the end has the real figures.

With a native model none of this applies: the body goes to the upstream as sent, apart from the top-level fields the shim [leaves out](shim-config.md#native-fields).

## Count tokens

`POST /v1/messages/count_tokens` takes the body of a Messages request and answers `{"input_tokens": 1234}`.

The number is the router's own estimate and not a tokenizer's result. It serves to judge the length of a conversation, not to compute a bill. The key needs access to `/v1/messages` and to the model. The request does not wait in the queue and counts against no budget. An alias's instructions are included.

## Models

`GET /v1/models` lists the models that connected clients offer and the key may use, and the aliases that lead to at least one of them.

```json
{
  "object": "list",
  "data": [
    {
      "id": "qwen3-30b-a3b",
      "object": "model",
      "created": 0,
      "owned_by": "system",
      "context_window": 32768
    }
  ]
}
```

`context_window` is the size in tokens. For an alias it is the smallest among the models behind it.

## Free slots

`GET /v1/models/slots` lists the models that have a free slot for this key now, with `model`, `available_slots`, `total_slots`, `context_window` and `aliases`. It is a snapshot. A slot can be gone by the time a request arrives, which then waits in the queue.

## Limits

| Limit | Value |
|---|---|
| Request body | `server.max_request_mb`, 8 MiB by default and 15 at most |
| JSON nesting | 1,000 levels |
| Field names | Each once per object, regardless of case; otherwise 400 |
| `temperature`, `top_p` | Brought into 0 to 2 and 0 to 1 |
| Answer | 16 MiB per message from the client |

`count_tokens` answers 400, not 413, for a body over the limit.
