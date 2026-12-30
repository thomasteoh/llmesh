# Optimisation

This page describes each option under **Optimization** in Settings: what it changes, its default, and when to leave it off. They apply to the whole router, and to requests that arrive after saving.

Two are on by default, because they affect only where and when a request runs. The rest change requests or answers and are off.

| Option | Default | Changes what the model sees |
|---|---|---|
| [Prefer the client that has seen the prompt](#prefer-the-client-that-has-seen-the-prompt) | On | No |
| [Wait briefly for a busy client](#wait-briefly-for-a-busy-client) | On | No |
| [Share one run between identical requests](#share-one-run-between-identical-requests) | Off | No |
| [Repeat stored answers](#repeat-stored-answers) | Off | No |
| [Shorten tool results](#shorten-tool-results) | Off | Yes |
| [Drop system prompt lines](#drop-system-prompt-lines) | Off | Yes |
| [Trim messages and clamp parameters](#clean-requests) | Off | Yes |

Clearing a number and saving puts its default back.

## Prefer the client that has seen the prompt

Backends such as llama.cpp keep the prompt they evaluated last. If the next one starts the same way, they evaluate only the rest. This option sends a request to the client that was last sent the longest part of its beginning, and moves it up that client's queue.

| Setting | Default | Range | Raise it to |
|---|---|---|---|
| **Queue head start** | 30 seconds | 0 to 600 | Reuse more, at the expense of requests that arrived earlier |
| **Weight of a running job** | 2,000 tokens | 0 to 1,000,000 | Spread work over more clients |

It matters most for long conversations and agents, which send a growing prompt each turn. It has no effect with a single client that has a single slot, apart from the order of the queue.

Turn it off to have strict arrival order within a priority. The router compares hashes of the prompt's parts and does not keep the text.

To check, look at **Cached** in the breakdown on the [Performance](performance.md) page.

## Wait briefly for a busy client

If the client that has seen the prompt is busy and another is free, the router can hold the request for the busy one. It waits no longer than the free one would need to catch up, and at most for **Longest wait**: 20 seconds by default, 1 to 300.

It applies only to clients whose backend has reported reusing prompts. Turn it off if a predictable wait matters more than total time.

## Share one run between identical requests

If an owner sends a request while an identical one of theirs is running, one run answers both. The second adds nothing to usage.

Leave it off if anyone sends the same prompt several times to compare answers, because they would all be the same.

**Ignore JSON formatting** also matches requests that differ only in the order of JSON keys or in whitespace. It affects the comparison and not the request.

## Repeat stored answers

The router keeps answers in memory and returns one when the same owner sends the same request again. It applies to:

- Requests with `temperature` 0.
- Requests with the header `Cache-Control: max-age=N`, for answers up to N seconds old.

`Cache-Control: no-cache` asks for a new answer, and `no-store` also keeps it from being stored.

| Setting | Default | Range |
|---|---|---|
| **Keep answers for** | 10 minutes | 1 to 1,440 |
| **Memory for answers** | 64 MB | 1 to 4,096 |

Answers over 1 MiB are not kept, and a restart clears them all. The response header `X-Cache` says `HIT` or `MISS`, and `Age` gives the age of a stored answer in seconds. A hit costs no tokens.

Leave it off if callers use temperature 0 and expect the model to run every time, as benchmarks do.

## Shorten tool results

These options remove text from the results of tools in long conversations. They save prompt tokens, and they can make answers worse: an agent that no longer sees a result may run the tool again. The page shows what share of prompt tokens each would remove, measured on 1 in 8 requests with tool results while they are off. Look at that first.

**Clear the oldest near the context limit** replaces the oldest tool results with a note once a prompt reaches **Start at**, 80% of the context window by default (20 to 95). It keeps the **Newest results to keep**, 5 by default (1 to 100), and leaves results under 1,024 bytes alone. The window is the largest of any client that could take the request. The backend must read the changed prompt again, so the option clears in large steps.

**Replace repeats with a reference** handles a result that is the same as an earlier one. The later copy becomes a note that names the earlier call. It applies to results of at least 2,000 characters (200 to 1,000,000). Of the three, it loses the least, because the first copy stays.

**Remove JSON whitespace** applies to results that are JSON as a whole. Leave it off if agents edit JSON files, because the text they see would no longer match the file.

## Drop system prompt lines

Some tools begin the system prompt with an ID or a time that changes with every request, so backends cannot reuse anything after it. This option removes lines that start with the given text. It takes up to 20 beginnings of 4 to 200 characters, one per line.

Choose beginnings that match only the changing line. A short one may remove instructions as well.

## Clean requests

**Trim messages** trims the whitespace around plain-text messages and drops empty ones. **Collapse spaces** also shortens runs of spaces within lines, which breaks indented code and tables in prompts. It needs the first option.

**Clamp parameters** brings `temperature` into 0 to 2 and `top_p` into 0 to 1, for clients that send values a backend refuses. Without it, the backend decides.

## Requests in their own format

Requests that a shim passes on [unchanged](../deploy/shim.md#pass-anthropic-requests-through-unchanged) are not affected by the options for tool results and system prompt lines.

[Scheduling](../architecture/scheduling.md) explains how the first two fit into the choice of a client.
