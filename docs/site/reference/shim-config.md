# Shim configuration

This page lists the flags and configuration fields of `llmesh-shim`, and the contract for command backends.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-config` | `/config.yaml` | Path of the configuration file |
| `-version` | | Print the version and exit |

## Example

```yaml
router_url: "wss://llmesh.example.com/ws/client"
router_token: "ct-yourname-yourtoken"
max_concurrent: 4
models:
  - name: "gpt-4o-mini"
    context_size: 128000
    backend:
      type: http
      url: "https://api.openai.com"
      format: openai
      auth_type: bearer
      auth_value: "${OPENAI_API_KEY}"
```

## Fields

| Field | Default | Meaning |
|---|---|---|
| `router_url` | Required | Address of the router. `/ws/client` is added if there is no path. |
| `router_token` | Required | The client token |
| `max_concurrent` | 4 | Jobs at a time in total |
| `models` | At least one | List of models |
| `shutdown_drain` | `60s` | As for the [client](client-config.md#fields) |
| `metrics_addr` | Off | Listen address for [expvar figures](metrics.md#client-and-shim) |

### Per model

| Field | Default | Meaning |
|---|---|---|
| `name` | Required | Name offered to the router and sent to the upstream |
| `context_size` | Unknown | Context window in tokens. Not detected, so set it. |
| `max_concurrent` | None | A limit for this model below the total |
| `backend` | Required | See below |

### Backend

| Field | Default | Meaning |
|---|---|---|
| `type` | Required | `http` or `command` |
| `timeout` | `30m` | Longest time for a whole request |
| `idle_timeout` | `5m` | Longest silence within a stream |

For `type: http`:

| Field | Default | Meaning |
|---|---|---|
| `url` | Required | Base address of the API |
| `format` | Required | `openai` or `anthropic` |
| `auth_type` | `none` | `bearer`, `header` or `none` |
| `auth_header` | | Header name for `auth_type: header` |
| `auth_value` | | The key. `${NAME}` is replaced from the environment, in this field only. A variable that is not set gives a warning at start. |
| `max_tokens_field` | By address | `max_tokens` or `max_completion_tokens`, for `format: openai` |
| `extra_params` | By address | Send settings that OpenAI's own API does not have, for `format: openai` |
| `default_max_tokens` | 4096 | Sent if the caller gave no limit, for `format: anthropic`, which requires one |
| `native` | false | Send Anthropic requests on [as they came](../architecture/request-lifecycle.md#native-passthrough), for `format: anthropic` |
| `native_fields` | None | More [top-level fields](#native-fields) to send with `native` |

For `type: command`, `command` is the shell command to run. See [Command backends](#command-backends).

The shim reports no input types, so the router sends it images and audio without knowing whether the upstream accepts them.

## Upstreams in OpenAI format

For api.openai.com the shim sends `max_completion_tokens` and leaves out `top_k`, `min_p`, `typical_p`, `repeat_penalty`, `json_schema`, `grammar` and `chat_template_kwargs`, which that API refuses. Any other address gets `max_tokens` and all settings. The two fields above override this. Reasoning text from earlier turns is not sent.

## Upstreams in Anthropic format

The shim builds a Messages request with version `2023-06-01`. It marks the last tool, the system prompt and the last message for prompt caching. Of `response_format` it uses `json_schema` only. It cannot send audio. Settings with no counterpart are dropped, with one log line for each.

## Native fields

With `native: true` these top-level fields of the caller's body are sent on:

`cache_control`, `compaction`, `container`, `context_management`, `diagnostics`, `inference_geo`, `max_tokens`, `messages`, `metadata`, `output_config`, `output_format`, `resumption`, `server_timeout_minutes`, `service_tier`, `speed`, `stop_sequences`, `system`, `temperature`, `thinking`, `tool_choice`, `tools`, `top_k`, `top_p`

The shim sets `model` and `stream` itself. Anything else is left out unless `native_fields` names it. `fallbacks` is one of those, because it can name models that the router has not checked the caller may use. `mcp_servers`, `thread`, `billing_policy` and `fallback_credit_token` are others.

Server tools such as web search are part of `tools`. The upstream bills them to the shim's key.

## Command backends

For each job the shim runs `sh -c` with the command and writes one JSON object to its standard input: the request, with `messages`, `max_tokens`, `temperature`, `stream`, `tools` and `params` among its fields.

For a non-streaming request the command prints one JSON object:

```json
{"content": "Hello.", "finish_reason": "stop",
 "usage": {"prompt_tokens": 9, "completion_tokens": 3, "total_tokens": 12}}
```

`reasoning_content` and `tool_calls` are optional, as is `usage`.

For a streaming request it prints one object per line:

```json
{"delta": "Hel", "done": false}
{"delta": "lo.", "done": false}
{"delta": "", "done": true, "finish_reason": "stop"}
```

Rules:

- The last line must have `"done": true`. A command that ends without it counts as failed.
- Lines that are not JSON are skipped in a stream.
- Standard error goes to the shim's log.
- The command runs in its own process group. When the job is cancelled or times out, the shim kills the whole group.
- The command inherits the shim's environment, including API keys in it.
- A failed attempt can be retried elsewhere or on the same shim, so a command with side effects can run twice.
