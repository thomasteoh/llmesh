# Shim

This page connects a hosted API, or a program of your own, to the router as if it were a machine with a model. Every field is in the [shim configuration reference](../reference/shim-config.md).

The shim holds the API key for the hosted service. Callers never see it. They use llmesh keys, and the provider bills the shim's key for everything they send.

## Run it

Create a token on the **Clients** page, as for a [client](client.md). The router serves the binaries, for the same four platforms:

```bash
curl -fL -o llmesh-shim https://llmesh.example.com/downloads/llmesh-shim-linux-amd64
chmod +x llmesh-shim
export OPENAI_API_KEY=your-provider-key
./llmesh-shim -config ./shim-config.yaml
```

To run it in a container, build it from the repository. The project publishes no shim image.

```bash
cp shim/config.yaml.example shim/config.yaml       # then edit it
docker compose -f docker-compose.shim.yml up -d --build
```

The compose file passes `OPENAI_API_KEY` and `ANTHROPIC_API_KEY` from the host's environment. Add a line for each other variable the config uses.

## Point it at an HTTP API

```yaml
router_url: "wss://llmesh.example.com/ws/client"
router_token: "ct-yourname-yourtoken"
max_concurrent: 4

models:
  - name: "gpt-4o"
    context_size: 128000
    backend:
      type: http
      url: "https://api.openai.com"
      format: openai
      auth_type: bearer
      auth_value: "${OPENAI_API_KEY}"

  - name: "claude-sonnet-4-5"
    context_size: 200000
    backend:
      type: http
      url: "https://api.anthropic.com"
      format: anthropic
      auth_type: header
      auth_header: x-api-key
      auth_value: "${ANTHROPIC_API_KEY}"
```

`name` is both what callers ask for and the model name sent upstream. To offer it under another name, use an [alias](../guides/aliases.md).

The shim replaces `${NAME}` in `auth_value` with the environment variable. An unset variable becomes an empty string with a warning at start. `$NAME` without braces is left as it is.

The base `url` may end in `/v1` or not. The shim adds `/v1/chat/completions` for `format: openai` and `/v1/messages` for `format: anthropic`.

`max_concurrent` is the number of requests in flight across all models, 4 by default. A model can have a lower limit of its own. Match both to the provider's rate limits.

### Settings the provider does not know

With `format: openai` the shim looks at the host in `url`. For OpenAI's own API it sends the token limit as `max_completion_tokens` and leaves out parameters that API does not have, such as `top_k`. For any other server it sends `max_tokens` and every parameter. `max_tokens_field` and `extra_params` override this.

Anthropic requires `max_tokens`. When the caller sends none, the shim sends 4096, or `default_max_tokens`.

### Time limits

| Field | Default | Covers |
|---|---|---|
| `timeout` | `30m` | The whole request |
| `idle_timeout` | `5m` | Silence during a streamed answer |

Both also apply to command adapters.

## Use another llmesh router

A shim can offer the models of a second llmesh router on this one. To the other router it is an ordinary caller with an API key.

1. On the other router, create an API key. Limit it to the models you want to use, under **Only these models**.
2. On this router, create a client token.
3. Run a shim with that token and the other router's address:

```yaml
router_url: "wss://llmesh.example.com/ws/client"
router_token: "ct-yourname-yourtoken"
max_concurrent: 4

models:
  - name: "qwen3-30b-a3b"
    context_size: 32768
    backend:
      type: http
      url: "https://other-llmesh.example.com/v1"
      format: openai
      auth_type: bearer
      auth_value: "${OTHER_LLMESH_KEY}"
```

`name` must be a model or alias that the key can see in the other router's `/v1/models`. List each one, because the shim does not look them up. Its `context_window` there is the value for `context_size`.

What to expect:

- The other router sees one caller. All requests count towards the key's owner there, with that owner's access rules, budget and priority.
- It has its own queue. Time spent there shows on this router as a slow first token, not as queue wait.
- This router counts the same tokens for its own caller. Set a [price](../guides/costs-and-budgets.md) on one of the two if you add their costs together.
- Policies on this router see the model as served by a shim.

Do not let two routers offer each other the same model. Neither recognises a request that has been through it before, so one can go back and forth until a time limit ends it.

## Pass Anthropic requests through unchanged

The router normally converts a request on `/v1/messages` to its internal form, and the shim converts it back. That loses what the internal form has no place for: prompt cache markers, thinking signatures, documents and server tools. `native: true` sends the caller's own body instead:

```yaml
    backend:
      type: http
      url: "https://api.anthropic.com"
      format: anthropic
      native: true
      auth_type: header
      auth_header: x-api-key
      auth_value: "${ANTHROPIC_API_KEY}"
```

It applies to requests that arrive on `/v1/messages`. Requests on the other endpoints to the same model are converted as before. A request the router cannot convert at all goes only to a native model, and gets a 400 if none is online for the name it asked for.

The shim replaces `model` and `stream`, sets the `anthropic-version` header to `2023-06-01`, passes on the caller's `anthropic-beta` header, and sends only these other top-level fields:

`cache_control`, `compaction`, `container`, `context_management`, `diagnostics`, `inference_geo`, `max_tokens`, `messages`, `metadata`, `output_config`, `output_format`, `resumption`, `server_timeout_minutes`, `service_tier`, `speed`, `stop_sequences`, `system`, `temperature`, `thinking`, `tool_choice`, `tools`, `top_k`, `top_p`

It drops every other field and logs the first time for each model. Five known fields are left out for a reason:

| Field | Why it is left out |
|---|---|
| `fallbacks` | Names other models, which the router has not checked the caller may use |
| `mcp_servers` | Makes the provider connect to servers of the caller's choice |
| `thread` | Keeps conversations at the provider under a key that all callers share |
| `billing_policy`, `fallback_credit_token` | Decide who pays |

To send one of them, list it:

```yaml
      native: true
      native_fields: ["mcp_servers"]
```

!!! warning
    With `native: true`, callers can use the provider's server tools, such as web search. The provider bills them to the shim's key, and llmesh does not count them in its costs.

An [alias](../guides/aliases.md) with instructions, settings or an answer format has to change the request, so requests through it are converted, and one that cannot be converted gets a 400. The tool-result and system-line options under [Optimisation](../guides/optimization.md) leave native requests alone.

## Run a command

`type: command` starts a program for each request:

```yaml
models:
  - name: "echo"
    backend:
      type: command
      command: "python3 /opt/llmesh/adapter.py"
```

The shim runs the line with `sh -c`. The program gets one JSON object on standard input and writes its answer to standard output. This adapter repeats the last message:

```python
import json, sys

req = json.load(sys.stdin)
text = "You said: " + req["messages"][-1]["content"]

if req["stream"]:
    for word in text.split(" "):
        print(json.dumps({"delta": word + " "}), flush=True)
    print(json.dumps({"done": True, "finish_reason": "stop"}), flush=True)
else:
    print(json.dumps({"content": text, "finish_reason": "stop"}))
```

The rules it follows:

- `stream` in the input says which kind of answer to write.
- A whole answer is one JSON object with `content`, at most 10 MiB. `finish_reason` defaults to `stop`.
- A streamed answer is one JSON object a line. The last has `"done": true`. If the program ends without it, the request fails.
- Flush after each line, or the answer arrives all at once.
- `reasoning_content`, `tool_calls` and `usage` are optional in both kinds. Without `usage` the router has no token counts for the request, and budgets estimate them from its size.
- `content` in a message can be a list of parts instead of a string when a caller sends images.
- A non-zero exit code fails the request. Standard error goes to the shim's log.

When the caller leaves or a time limit passes, the shim kills the program and everything it started.

The shim image has `sh` and CA certificates only. An adapter in Python needs an image of your own that adds Python, or the binary run on a host that has it.

!!! warning
    The request on standard input is written by callers. Treat it as untrusted: do not build shell commands from it.

## Check that it worked

The log has `ws: registered with router` and the models. Then ask for one:

```bash
curl https://llmesh.example.com/v1/chat/completions \
  -H "Authorization: Bearer $LLMESH_KEY" \
  -d '{"model":"echo","messages":[{"role":"user","content":"Say hello."}]}'
```

The shim does not test its backends. A wrong provider key shows only when a request fails, as the provider's error. If the provider answers 429, 529, or 503 with `Retry-After`, the router prefers other clients for that model for the time given, or 10 seconds if none is.

Stopping works as it does for the [client](client.md#stopping): `shutdown_drain` is 60 seconds by default.
