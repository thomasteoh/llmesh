# Anthropic native passthrough

## Problem

Workers run OpenAI chat completions, so the router converts Anthropic
Messages requests into chat form (`translate.AnthropicInbound`). For
llama.cpp that is the only option. For a shim whose upstream *is*
Anthropic's API, the round trip Anthropic → chat → Anthropic loses what chat
form cannot carry:

- `cache_control` markers (the shim adds its own breakpoints instead)
- thinking blocks' signatures, which the API requires back when thinking is
  combined with tool use
- document blocks, server tools (web search, code execution), citations
- features switched on by `anthropic-beta`

Some of these the router cannot convert at all, so such requests were
refused with a 400.

## Design

The router keeps the caller's body next to its conversion and sends each
worker one or the other.

**Capability.** A model advertises the formats it takes verbatim in
`ModelInfo.Native` (`["anthropic"]`). The shim does so for a model with
`native: true`, which is valid only with `format: anthropic`. It is opt-in
because it lets callers use server tools billed to the shim's key.

**Ingress.** `/v1/messages` uses `AnthropicInboundNative`, which attaches
`InferenceRequest.Native` (`format`, `body`, `anthropic-beta` values). A body
that parses but cannot be converted comes back with no messages and
`Native.Required` set, instead of an error. The handler then checks
`ModelTakesNative` for the model and its alias targets:

| convertible | native worker connected | outcome |
|---|---|---|
| yes | yes | queued with the body attached |
| yes | no | body dropped, runs converted |
| no | yes | queued, native only |
| no | no | 400 with what could not be converted |

The dedup hash includes the native body, since a native-only request has no
messages to hash.

**Dispatch.** The scheduler skips clients that do not take the format for a
`Required` request. The job sent is `ForWorker().ForModel(formats)`: the
native body for a model that takes it, with messages, tools and params
cleared, or the converted request without the body. Only one is sent, which
keeps jobs within the WebSocket frame limit. The tracked request keeps both,
so a retry can go either way.

**Shim.** For a native job the shim sends the body with only `model` (the
resolved name, since the caller may have named an alias) and `stream` set by
the job, plus the caller's `anthropic-beta`. `readAnthropicStream` in native
mode attaches the upstream's events to each chunk it emits (`Chunk.Native`,
as `event:`/`data:` pairs), so every upstream event reaches the router
attached to a chunk that also describes the output in the usual fields.
A non-streaming reply carries the whole upstream body (`NativeBody`).

**Response.** The hub takes `Native` and `NativeBody` only from the client
holding the job, and only if that client's model was sent the native body. A
converting worker cannot inject raw events into a caller's stream. In
`streamResponse` the first chunk with native events switches the response to
passthrough, unless the router's own streamer has already written. The
batch path returns `NativeBody` as is. Usage, stats and logging still come
from the chunk fields.

A coalesced follower gets the same chunks. A streaming follower passes the
events through like the leader. A non-streaming follower of a streaming
leader builds its answer from the chunk fields, which is valid but loses the
signatures. The reverse case (a streaming follower of a non-streaming
leader) falls back to the router's streamer.

## Alongside

The shim now emits Anthropic tool calls as OpenAI deltas while they stream
(start with id and name, then one per `input_json_delta`), so converted and
native streams both show tool calls as they are written. It also reads
cache usage from both stream and batch responses.

## Not done

- Passthrough for OpenAI-format callers to OpenAI upstreams. Chat form is
  OpenAI's own, so the conversion loses little there.
- Choosing a native worker over an idle converting one for a convertible
  request. The scheduler treats them alike.
