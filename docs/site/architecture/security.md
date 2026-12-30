# Security model

This page says who has to trust whom, how each kind of credential works, how the router decides what a user may do, and what operators and client owners can see.

## Trust boundaries

--8<-- "trust.svg"

llmesh limits what users can do to each other through its interfaces. It cannot protect a request from the machines that process it:

- **The router operator** controls the process that holds every prompt while it is being served. The interfaces do not show prompts, but someone with access to the host can read them.
- **The client owner** controls the machine that runs the job. The program receives the messages, tools and settings in full. It does not receive the caller's name or key.
- **A shim's upstream** receives the request too. With a shim to a hosted API, prompts leave your network.

There is no end-to-end encryption between caller and client. To keep sensitive requests on certain machines, restrict which clients a user may use, or address one client with `model@owner/client`.

The router speaks plain HTTP. TLS is the job of the reverse proxy in front of it.

## Credentials

| Credential | Form | Used for | Lifetime |
|---|---|---|---|
| API key | `sk-<owner>-<32 hex digits>` | `/v1/*` | Until revoked, or an expiry date |
| Client token | `ct-<owner>-<32 hex digits>` | `/ws/client` | Until revoked |
| Portal token | `pt-<user>-<32 hex digits>` | [Portal API](../reference/portal-api.md) | 1 to 365 days |
| Session | Cookie | The portal | 24 hours |
| Password | At least 8 characters, at most 72 bytes | Signing in | Until changed |

Keys and tokens contain 128 random bits. The router stores only their SHA-256 hash and shows the secret once, at creation. A credential of one kind is not accepted where another is expected.

Disabling a user ends their sessions and stops their keys, client tokens and connections. Revoking a key also stops requests that are still waiting in the queue; a running one finishes.

## Sessions

The cookie is `HttpOnly`, `SameSite=Lax`, limited to `/portal`, and `Secure` when the request came over TLS. Behind a proxy that needs `server.trust_proxy_headers`, because the router otherwise sees plain HTTP. The router stores only a hash of the session ID.

Every form post needs a token bound to the session, in a field or in the `X-CSRF-Token` header. Changing a password ends the user's other sessions. Resetting one, or disabling the user, ends all of them.

## Sign-in

Users sign in with a password, with a link sent by email, or through GitHub, Google or an OpenID Connect provider. GitHub and Google work only for accounts that have already been linked to them. An OpenID Connect provider can create accounts and map groups to roles. [Sign-in](../guides/sign-in.md) covers the setup.

Email links work for 15 minutes and once. They are kept in memory, so a restart invalidates them.

On a new router, whoever opens the setup page first creates the owner account. Do that before the router is reachable by others.

Sign-in routes have limits per address and minute, 5 for passwords. IPv6 addresses count by their /64 network. After 15 wrong passwords an account accepts one attempt a minute, except from an address that already has a session for it.

These limits depend on seeing the caller's address. Behind a proxy without `trust_proxy_headers`, all users share one address. With the setting on and no proxy in front, a caller can invent addresses.

## Authorization

A user has roles, for the whole router or within a team. A role is a list of actions such as `client.create` or `usage.view`, many with a scope: `own`, `team` or `any`. Policies add conditions on top, for example on the model, the time or the source address.

The router decides in this order:

1. An unknown action is denied.
2. If a deny policy applies, the action is denied.
3. To use a model or a client, a user needs both a role with that action and a grant. For models the grant is an allow policy. For clients it is the client's sharing mode.
4. For anything else, a role or an allow policy is enough.
5. Otherwise the action is denied.

A condition that cannot be evaluated, because an attribute is missing, counts as false in an allow policy and as true in a deny policy. Both fail towards refusal.

New routers have one policy, `models-default`, which lets everyone use every model. Restricting models starts with changing it. [Access](../guides/access.md) shows how, and describes the built-in roles.

Two guards apply to changes. Users can only grant roles whose permissions they hold themselves. And the router refuses a change that would leave no enabled owner able to manage users, roles and policies.

An API key can be narrower than its owner: limited to certain models and to certain endpoints. It can never do more.

## What each person can see

| Person | Sees | Does not see |
|---|---|---|
| Caller | Own requests: model, client if permitted, timings, tokens, cost | Other users' requests |
| Client owner, in the portal | Jobs running on the client: owner, key label, model, length, timing. Can cancel them. | Message text |
| Client owner, on the machine | Everything the job contains | Who sent it |
| Holder of `usage.view` for any owner | Everyone's usage, timings, costs, failures | Message text |
| Holder of `settings.view` | Settings and recent router logs | Stored passwords and secrets, which forms do not show again |
| Operator of the host | Memory, database file, logs, network traffic behind the proxy | |

## Unauthenticated endpoints

`/health`, `/metrics` and `/downloads/` answer anyone who can reach them.

- `/health` and `/metrics` reveal model names, the number of clients, load and token totals. They contain no user or client names.
- `/downloads/` serves the client and shim programs contained in the image. They hold no configuration.

Block these paths at the proxy if that is too much for your network.

## Outbound requests from the router

The router itself connects out only where a feature needs it: SMTP, the sign-in providers, and webhooks. Webhooks do not follow redirects and refuse link-local and cloud metadata addresses. They can reach other private addresses, so permission to manage webhooks is permission to send POST requests into the router's network.

## The client machine

`llmesh-client` makes one outbound connection to the router and opens no port by itself. Two optional listeners exist, for metrics and for the [local API](../reference/client-config.md#local-api). The router can send it jobs and cancellations. It cannot send commands, files or updates.

`llmesh-shim` with a `command` backend runs that command through `sh` for each job. The request goes to the command's standard input, never into the command line. What the command does with it is up to the command.
