# Aliases

An alias is a name that callers send as `model` and that the router turns into one of several models. This page covers pointing one at models, putting them in order, changing requests on the way, and aiming a request at a single machine.

Only people with the permission `alias.manage` can change aliases: owners, admins and operators. Aliases are shared by everyone on the router. They are on the **Aliases** page.

## Point a name at models

Enter the alias, the model and a tier, and select **Add alias**. Repeat with the same alias to add another model. The change applies from the next request.

An alias can name a model that no machine offers at the moment. Requests use it once one does. Use exact model names. An alias cannot point at another alias.

An alias gives no access. The router leaves out the models behind it that the caller may not use, and refuses the request if none is left. `/v1/models` lists an alias when the caller can reach at least one of its models, with the smallest context window among those.

## Tiers

A tier is a whole number from 0, and lower is preferred. Blank means 0.

| Setup | Result |
|---|---|
| Two models on tier 0 | Requests go to whichever has room, preferring a machine that has seen the prompt |
| One on tier 0, one on tier 1 | Tier 1 takes a request while everything on tier 0 is busy or offline |

A request does not wait for tier 0 if tier 1 has a free slot. If a first try fails before any output, the next one starts again with all the alias's models.

Moving a model up or down in the list renumbers the tiers so that each model has its own.

An example: `fast` on a local machine, with a hosted model for when it is busy.

| Alias | Model | Tier |
|---|---|---|
| `fast` | `gemma-4-12b` | 0 |
| `fast` | `gpt-4o-mini` | 1 |

## Change what an alias does

**Behaviour** next to an alias opens its page. Everything there applies only to requests that use the alias's name. A request for the model itself is not changed. Removing the alias's last model deletes the behaviour with it.

### Instructions

Up to 64 KB of text, sent before the caller's own system prompt. The caller's prompt is kept. Instructions steer the model and do not bind it, so do not rely on them to keep something secret or forbidden.

### Settings

Temperature, top-p, the longest answer and reasoning effort have fields. Others go under **Other settings**, one to a line, as `seed = 42`.

| | Caller sends none | Caller sends one |
|---|---|---|
| Setting | Yours is used | The caller's is used |
| Setting marked **Fixed** | Yours is used | Yours is used |

A fixed `max_tokens` is a ceiling: a caller can ask for less.

### Answer format

**One label from a list** makes the model answer `{"label": "billing"}` with one of at most 200 labels. **JSON that follows a schema** takes a JSON Schema of up to 64 KB with no references to other documents.

The router tells the model the format and asks the backend to enforce it. Whether it does depends on the backend. **Check answers before sending them** makes the router compare the answer with the format and return a 502 rather than an answer that does not fit.

**Extra tries** allows 0 to 3 more attempts, each showing the model its bad answer and what was wrong with it. An answer cut off by the token limit is not tried again. Tokens of every try count.

What an answer format rules out:

- Requests with tools get a 400, unless `tool_choice` is `none`.
- A checked stream arrives in one piece at the end.
- The check covers form, not whether the answer is right.

An alias with any behaviour converts requests that would otherwise pass to a shim [unchanged](../deploy/shim.md#pass-anthropic-requests-through-unchanged). A request that cannot be converted gets a 400.

## Check it

```bash
curl -s https://llmesh.example.com/v1/chat/completions \
  -H "Authorization: Bearer $LLMESH_KEY" \
  -d '{"model":"fast","messages":[{"role":"user","content":"Say hello."}]}'
```

The answer's `model` says `fast`. The model and machine that ran it are in the request list on the [Performance](performance.md) page.

## Send to one client

`model@client` sends the request to that machine or nowhere:

| Name | Reaches |
|---|---|
| `qwen3-30b-a3b@workstation` | Your own client `workstation`, or the only one by that name |
| `qwen3-30b-a3b@alice/workstation` | The one that belongs to `alice` |
| `qwen3-30b-a3b@team:research/workstation` | The one that belongs to the team `research` |

The Clients page has a button that copies the full name. Aliases work before the `@` too.

This does not go around access. A client that is private to somebody else answers as if it were not there, with a 503. If the machine is busy, the request waits for it. If two machines match a short name and neither is yours, the router answers 400 and asks for the owner.
