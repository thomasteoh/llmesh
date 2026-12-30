# First request

This page goes from a running router to an answer, with curl first and then the OpenAI and Anthropic SDKs. It assumes a [router](../deploy/router.md) with an owner account and at least one connected [client](../deploy/client.md) or [shim](../deploy/shim.md).

## Create a key

On the **API keys** page, under **Create a key**, enter a name and select **Create key**. The portal shows the key once. It starts with `sk-`.

The examples read three variables:

```bash
export LLMESH_URL=https://llmesh.example.com
export LLMESH_KEY=sk-yourname-yourkey
export LLMESH_MODEL=qwen3-30b-a3b
```

## List the models

```bash
curl -s "$LLMESH_URL/v1/models" -H "Authorization: Bearer $LLMESH_KEY"
```

The answer lists the models that a connected machine offers and this key may use, and the [aliases](aliases.md) that lead to them. Copy an `id` into `LLMESH_MODEL`. Names must match exactly.

An empty list means that no client with a model is connected, or that [access rules](access.md) or the key's own limits leave nothing. The model name `any` picks any model the key may use.

## Send a request

```bash
curl -s "$LLMESH_URL/v1/chat/completions" \
  -H "Authorization: Bearer $LLMESH_KEY" \
  -H "Content-Type: application/json" \
  -d "{
    \"model\": \"$LLMESH_MODEL\",
    \"messages\": [{\"role\": \"user\", \"content\": \"Say hello.\"}]
  }"
```

The answer has the shape of OpenAI's chat completions:

```json
{
  "id": "16d0cdf6-621c-4464-9037-3dc48c16157a",
  "object": "chat.completion",
  "created": 1798550710,
  "model": "qwen3-30b-a3b",
  "choices": [
    {
      "index": 0,
      "message": {"role": "assistant", "content": "Hello."},
      "finish_reason": "stop"
    }
  ],
  "usage": {"prompt_tokens": 9, "completion_tokens": 4, "total_tokens": 13}
}
```

`model` repeats the name in the request, also when that was an alias or `any`. The request list on the [Performance](performance.md) page shows which model and client answered. `usage` is missing when the backend reports none.

## Stream it

Add `"stream": true`, and give curl `-N` so it does not hold output back:

```bash
curl -sN "$LLMESH_URL/v1/chat/completions" \
  -H "Authorization: Bearer $LLMESH_KEY" \
  -H "Content-Type: application/json" \
  -d "{\"model\": \"$LLMESH_MODEL\", \"stream\": true,
       \"messages\": [{\"role\": \"user\", \"content\": \"Say hello.\"}]}"
```

Each piece arrives as a `data:` line. The last piece carries `finish_reason`, with `usage` if the backend reports it, and `data: [DONE]` ends the stream. While the request waits in the queue or the model reads the prompt, the router sends the comment `: ping` every 15 seconds. SSE parsers skip it.

If the pieces arrive all at once, a proxy is holding them back. See [Reverse proxy and TLS](../deploy/router.md#reverse-proxy-and-tls).

## The OpenAI SDK

The base URL ends in `/v1`:

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url=os.environ["LLMESH_URL"] + "/v1",
    api_key=os.environ["LLMESH_KEY"],
)

answer = client.chat.completions.create(
    model=os.environ["LLMESH_MODEL"],
    messages=[{"role": "user", "content": "Say hello."}],
)
print(answer.choices[0].message.content)

stream = client.chat.completions.create(
    model=os.environ["LLMESH_MODEL"],
    messages=[{"role": "user", "content": "Say hello."}],
    stream=True,
)
for chunk in stream:
    if chunk.choices and chunk.choices[0].delta.content:
        print(chunk.choices[0].delta.content, end="", flush=True)
print()
```

`client.responses.create` works as well, on `/v1/responses`. The router stores no conversations, so it refuses `previous_response_id`.

## The Anthropic SDK

The base URL has no `/v1`, because the SDK adds it. The model can be any on the router, not only Anthropic's:

```python
import os
from anthropic import Anthropic

client = Anthropic(
    base_url=os.environ["LLMESH_URL"],
    api_key=os.environ["LLMESH_KEY"],
)

message = client.messages.create(
    model=os.environ["LLMESH_MODEL"],
    max_tokens=200,
    messages=[{"role": "user", "content": "Say hello."}],
)
print(message.content[0].text)

with client.messages.stream(
    model=os.environ["LLMESH_MODEL"],
    max_tokens=200,
    messages=[{"role": "user", "content": "Say hello."}],
) as stream:
    for text in stream.text_stream:
        print(text, end="", flush=True)
print()
```

Tools that only take environment variables usually read `OPENAI_BASE_URL` and `OPENAI_API_KEY`, or `ANTHROPIC_BASE_URL` and `ANTHROPIC_API_KEY`. The same two base URLs apply.

`/v1/messages/count_tokens` answers with an estimate. The router has no tokenizer.

## If it fails

| Status | Meaning | Do |
|---|---|---|
| 401 `invalid api key` | The key is wrong, revoked or expired, or its owner is disabled | Create a new key, or enable the owner |
| 503 `no worker available for model ...` | The name is misspelled, or no machine that offers it is online and open to this key | Compare with `/v1/models`, then look at the **Clients** page |
| 403 `access to model ... denied` | An access rule or the key's own limits | [Access](access.md) |
| 429 `insufficient_quota` | A budget is used up. The message says which and when it resets | [Costs and budgets](costs-and-budgets.md) |
| 429 `rate_limit_error` | The key already has as many requests running as it may | Wait for one to finish |
| 400 `context_length_exceeded` | The prompt is too long for every machine that could take it | Shorten it |

[Errors](../reference/errors.md) lists them all.
