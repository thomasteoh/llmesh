# Keys and tokens

This page says which credential to use where, how to limit an API key, and what stops when one is revoked.

## Three kinds

| | API key | Client token | Portal token |
|---|---|---|---|
| Starts with | `sk-` | `ct-` | `pt-` |
| Used by | Programs that send requests | `llmesh-client` and `llmesh-shim` | Scripts that manage the router |
| Lets the holder | Use models | Offer models, and receive the requests sent to them | Call the [portal API](../reference/portal-api.md) |
| Created on | API keys page | Clients page | Account page |
| Expires | Optionally | Never | Always, after 1 to 365 days |

None can stand in for another. The router stores a hash of each and shows the full value once, at creation. A lost key cannot be recovered, only replaced.

!!! warning
    A client token lets its holder register as a worker under any model name, and the router then sends it prompts. Treat it as carefully as a password.

## Owners

A key belongs to a user or a team and acts with that owner's access, not with that of the person using it. Its usage and [budget](costs-and-budgets.md) count towards the owner.

People with permission can create keys for others. **More options** then has an **Owner** field, which takes a username or `team:<id>`. A team's key keeps working when its members change.

## Limits on a key

All of them only narrow what the owner may do.

| Limit | Set | Effect |
|---|---|---|
| **Expires** | At creation, to never, 7, 30, 90 or 365 days. The portal API takes any number up to 3650 | Refused with 401 from then on |
| **Only these models** | At creation | Other models give 403 and are missing from `/v1/models` |
| **Only these endpoints** | At creation: chat completions, messages, responses | Other endpoints give 403 |
| Priority | At creation or later, with the permission `key.limits` | The order in the queue |
| Budget | Later, by anyone who manages the key | 429 when used up |
| Requests at once | Portal API only, with `key.limits` | 429 for each request above the limit |

Expiry, models and endpoints cannot be changed afterwards. Create a new key instead.

**Only these models** is a comma-separated list where `*` matches anything, as in `qwen3-*, gemma-4-12b`. Patterns match the names of models, never of aliases. A key can use an alias in two ways:

- The list has the alias's exact name. The key then reaches the alias's models through that name only.
- The list covers one or more of the models behind the alias. The key then reaches only those through it.

### Priority

`high` goes before `normal`, and `low` after both. It decides order, not speed: a running request is never interrupted. On a client that belongs to somebody, the owner's requests go first whatever their priority. Members cannot set priority. [Scheduling](../architecture/scheduling.md) has the full order.

### Requests at once

A key has no limit by default. The portal has no field for it, so set it with a portal token that has `key.view` and `key.limits`:

```bash
# Find the key's hash
curl -s https://llmesh.example.com/portal/api-keys \
  -H "Authorization: Bearer $LLMESH_PORTAL_TOKEN"

# Allow four at once; 0 removes the limit
curl -s https://llmesh.example.com/portal/api-keys/max-concurrent \
  -H "Authorization: Bearer $LLMESH_PORTAL_TOKEN" \
  -d key_hash=<key_hash> -d max_concurrent=4
```

The second call answers `{"ok":true}`. A request counts from when the router accepts it until its answer ends, including its time in the queue. The router refuses the ones above the limit with a 429 at once. It does not queue them.

## Revoking

**Revoke** on the API keys page takes effect at once and cannot be undone.

| Work | After the key is revoked, expires, or its owner is disabled |
|---|---|
| New requests | 401 |
| Requests in the queue | 401 when their turn comes. They do not run |
| Requests running | Finish normally. Cancel them on the **Clients** page if they must stop |

Revoking a client's token disconnects the machine, which cannot reconnect. The router sends the requests it was running to another client if none of the answer has reached the caller. The others fail. Disabling a user or a team does the same to all of their clients.

Revoking a key does not clear its usage. A new key with the same name and owner continues the old one's counts, budget use included.

## Replace a key without a gap

1. Create a second key with a different name and the same limits.
2. Move every program to it.
3. Watch **Last used** on the old key. It is updated at most once a minute.
4. Revoke the old key once it stays unused.
