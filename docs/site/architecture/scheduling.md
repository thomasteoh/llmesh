# Scheduling

This page says which waiting request runs next, on which client, and why a request can wait while a client looks free. All of it is decided by one loop in the router (`router/internal/scheduler`).

## The queue

Requests wait in one in-memory queue for the whole router. There is no queue per model or per client. By default it has no limit; with `timeouts.queue_max_depth` set, a new request that finds it full gets a 429. Requests that return to the queue after a failed attempt are always taken back.

Waiting is limited by time. A request that has had no sign of life from a client within `timeouts.ttft_minutes` of being queued, 15 by default, ends with an error.

The scheduler runs when a request arrives, when a client gains room, and every 5 seconds. Each run places requests until no client can take another.

## Which request runs next

For each client with a free slot, the scheduler picks the best waiting request that the client can take:

1. **Owner.** Requests whose owner also owns the client come first.
2. **Priority.** Then by the key's priority: high, normal, low.
3. **Arrival.** Then the oldest first. A request whose prompt the client already holds counts as having arrived earlier, by up to 30 seconds (see [affinity](#prompt-cache-affinity)).

It then compares the picks of all clients by the same order, places the best one, and starts again.

Owner comes before priority, so on its owner's machine a low-priority request from the owner runs before a high-priority one from somebody else. The owner of a team's client is the team: keys that belong to the team are preferred there, and the personal keys of its members are not.

## Which client gets it

If several free clients could run the same request, the first difference decides:

1. The lower [alias tier](#alias-tiers).
2. More of the prompt in cache, less the cost of joining running jobs. Each cached block counts 256 tokens and each running job counts against the client by 2,000 tokens (a setting).
3. A client with nothing running, before one with something running.
4. Among idle clients, the one with more slots. Among busy ones, the one with more free slots.

Speed does not count. A slow idle machine is chosen as readily as a fast one, unless an alias tier or the prompt cache says otherwise.

## When a client can take a request

Every one of these must hold. A request that fails one is skipped for that client and does not block the requests behind it.

| Condition | Detail |
|---|---|
| Serves the model | Exact name, or a model behind the alias, or any permitted model for the name `any` |
| Named client | A request for `model@owner/client` runs on that client only |
| Slots free | In total, and for the model if it has a limit of its own |
| May use the client | Access policies and the client's [sharing mode](#sharing) |
| Context fits | The estimated prompt plus `max_tokens`, unless the client does not report a context window |
| Input types | The model takes images or audio if the request has any, unless the client does not report input types |
| Native | A request that cannot be converted needs a [native](request-lifecycle.md#native-passthrough) model |
| Not limited | The backend is not in a rate-limit pause, unless every client that could run the request is |
| Not draining | The client is not shutting down |

`max_tokens` only steers: where prompt and `max_tokens` together exceed every window, the largest window is used as the requirement, so the request still runs.

## Sharing

A client's sharing mode decides who besides its owner may use it. For a client owned by a team, all members count as the owner side.

| Mode | Others are served |
|---|---|
| `private` | Never |
| `idle` | Only while no owner-side job and no local API request is running on the client |
| `shared` (the default) | Whenever a slot is free, after the owner's own waiting requests |

Three settings narrow the `idle` and `shared` modes. A list limits who is served, by user, team or role. A per-requester maximum limits how many jobs any one owner may have running on the client. Reserved slots are kept free for the owner side, per model or for all models.

Reserved slots stay empty when the owner is away. That is the usual reason for a request waiting while a client shows a free slot.

A running job is never stopped to make room. When the owner of an `idle` client sends a request while someone else's job is on it, that job finishes first if there is no other slot.

## Alias tiers

An alias names one or more models, each in a tier numbered from 0. The scheduler uses the lowest tier that has a client with room at that moment. If tier 0 is busy or offline, the request goes to tier 1 at once and does not wait for tier 0.

Models in the same tier share the load by the rules above. The alias is resolved again for each attempt, so a retry can land on another model.

A tier matters only between clients for one request. It never moves a request ahead of another in the queue.

## Prompt-cache affinity

llama.cpp and similar servers keep the evaluated prompt of recent requests. A conversation that returns to the same server skips most of its prompt evaluation. The router steers for this, and it is on by default.

**How it recognises a prompt.** It hashes the start of the prompt in blocks of 1,024 bytes, about 256 tokens, each hash including the ones before. For every client and model it remembers the blocks it has sent there, up to 32,768 of them, for 45 to 90 minutes. A match counts from 4 blocks, about 1,000 tokens. Only hashes are kept, with a seed that changes at every start.

**What it does with a match.** It prefers the matching client as described above, and moves the request up in that client's order by up to 30 seconds, in proportion to the share of the prompt that matches.

**Waiting for a busy client.** If the client that holds the prompt is busy and another is free, waiting can be faster than evaluating the prompt again. The router holds the request back when all of these are true:

- The busy client holds at least 16 blocks, about 4,000 tokens, more than the free one.
- That client has shown that it keeps prompts: its backend has reported cache hits for recent requests that should have hit.
- It is not in a worse alias tier than the free one.

The request waits at most as long as the free client would need to evaluate the difference, judged by its measured speed, and never more than 20 seconds after it arrived. Then it takes the free client.

The router does not know what a backend has really kept. A server that restarted or evicted the prompt is chosen for nothing until its results show it.

The numbers that administrators can change, with the other prompt options, are in [Optimisation](../guides/optimization.md).

## Rate-limited backends

When a backend answers 429, 503 with `Retry-After`, or 529, the router avoids that model on that client for the time given in `Retry-After`, 10 seconds if there is none, one hour at most. Requests go to other clients that can run them. If all are limited, the request is sent to one of them anyway, and the caller gets the backend's status.

## Starvation

Priority is strict and there is no ageing. A steady flow of high-priority requests that fills all slots keeps normal and low ones waiting until they time out. The same holds for an owner who keeps their own client full, for other people's requests that fit no other client.

The two mechanisms that change the order by time are bounded, at 30 seconds for the head start and 20 seconds for a hold, so they cannot starve a request by themselves.

To limit one key's share, give it a concurrency limit. To guarantee capacity to other people, set no reserved slots on the client and use tiers or more clients. The queue wait per model is in [Performance](../guides/performance.md) and in `llmrouter_queue_wait_seconds`.
