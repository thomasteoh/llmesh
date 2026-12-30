# Sharing a client

This page covers who can use the models on a machine, and how its owner keeps capacity for their own work. The settings are on the **Clients** page, with each client. Changing them takes the permission `client.share`, which owners have for their own clients and team maintainers for their team's.

## Who may use it

| Setting | Effect |
|---|---|
| **Private** | Only the owner's keys reach it. For a team's client, that means the team's keys and those of its members |
| **Share when idle** | Others' requests start only while none of the owner's own work is running on it |
| **Shared** | Everyone allowed by the [access rules](access.md). The default |

A private client takes no requests from anyone else, even if a policy allows them. Policies can narrow sharing but never widen it.

With **Share when idle**, the owner's work includes requests the machine gets through the client's local API. Work that somebody else has already started is not interrupted when the owner comes back.

The owner's requests go before others' in the queue for the machine, whatever the setting.

A change applies to requests that start from then on. Running requests finish.

## Limits for others

**Sharing limits** apply to everyone but the owner's side:

| Field | Effect | Blank |
|---|---|---|
| **Share only with** | Usernames, `team:<id>` or `role:<id>`, separated by commas | Everyone |
| **Jobs at once, per person** | How many requests one other user or team may have running on this client | No limit |
| **Slots kept for the owner** | Slots per model that others cannot take | None |

The **Reserved** column in the client's list of models sets the last one for a single model.

An example: a model has 4 slots, of which 1 is reserved. Others get at most 3, so the owner always finds one free. Reserving as many slots as the model has keeps others off that model.

If others' requests cannot run here, they go to another client with the same model. They wait if there is none free. If no other client has the model and this one is private to somebody else, they get a 503.

## Check it

1. Create a key as somebody else.
2. Call `/v1/models` with it. Models offered only by private clients are missing.
3. Send a request to `model@client`, as described under [Send to one client](aliases.md#send-to-one-client). A 503 means that the key cannot reach that machine.

!!! warning
    The person who runs a machine can read the prompts it receives. **Private** controls who can send work to a client. To keep prompts away from other people's machines, use [access rules](access.md) that deny `client.use`, or name a client with `@`.

[Scheduling](../architecture/scheduling.md) describes how the router weighs clients against each other.
