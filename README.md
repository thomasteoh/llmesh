# llmesh

llmesh lets you share your local AI models across a team without anyone needing to know which machine is running what.

You point all your tools — agents, scripts, IDE plugins — at one URL. llmesh takes care of routing each request to whichever of your machines has the right model free. When one machine is busy, requests wait in a queue and go to the next available one. When a machine goes offline, the rest keep working.

It speaks the same API formats as OpenAI and Anthropic, so anything that already works with those services works with llmesh without changes. Everything runs on your own hardware. Nothing leaves your network.

---

## Design philosophy

**Thin and focused.** The router routes requests — it does not run inference, transform outputs, or call external services. One job, done reliably.

**Self-hosted by default.** No accounts to create, no telemetry, no external dependencies at runtime. State lives in an embedded SQLite database on disk.

**Protocol-compatible.** OpenAI and Anthropic wire formats are supported natively. If a tool works with those APIs, it works with llmesh.

**Simple to operate.** One binary per role, configuration in YAML, state in a single embedded SQLite file. No external database, no message broker, no service mesh required.

**Network-friendly.** Client machines connect *out* to the router over WebSocket — no inbound firewall rules or port forwarding needed on client machines.

---

## System requirements

### Router

The router does not run inference and is deliberately lightweight.

- **OS:** Linux or macOS (x86-64 or ARM64)
- **RAM:** ~64 MB minimum under load
- **CPU:** Any — the router is I/O-bound, not compute-bound
- **Runtime:** Docker (for the published image), or Go 1.26+ to build from source
- **Network:** Reachable by both callers and client machines; TLS termination recommended (e.g. via a reverse proxy)

### Client (llmesh-client)

The client is a small binary that runs alongside your llama.cpp instance.

- **OS:** Linux (x86-64, ARM64) or macOS (Intel, Apple Silicon)
- **RAM:** ~10 MB for the client binary itself — GPU/RAM requirements are determined by your llama.cpp models
- **Runtime:** Requires a running llama.cpp HTTP server (`llama-server`) on the same machine
- **Network:** Outbound HTTPS/WSS to the router only; no inbound ports required

---

## Architecture

llmesh sits between callers (agents, tools, scripts) and the machines that run your models:

- **Router** — the single API endpoint. Pools all connected workers, handles authentication, request queuing, and affinity-based scheduling. Runs no inference itself.
- **Client (llmesh-client)** — a worker that runs next to a llama.cpp server. Connects out to the router over WebSocket and dispatches inference jobs to local llama.cpp. Can also expose a local OpenAI-compatible HTTP endpoint for direct access from other processes on the same machine — these requests bypass the router but share the same concurrency pool as router jobs, with local requests taking priority.
- **Shim (llmesh-shim)** — a worker that bridges to an external HTTP API (OpenAI, Anthropic, any OpenAI-compatible server) or a local shell command, instead of llama.cpp. No GPU required. Connects to the router the same way a client does.

Callers only need to know the router URL. Workers connect *out* to the router, so no inbound ports are needed on worker machines.

One router serves one fleet. Earlier releases could join a router to another as if it were a client (*upstream routers*). That was removed once teams, per-client sharing, and model access could divide one router between groups without losing who each request came from. On upgrade the upstream configuration is dropped, and the URLs are logged so their client tokens can be revoked on the other router. To draw on another llmesh router's capacity, run an `llmesh-shim` with an `http` backend pointed at that router's `/v1` and an API key it issued; that router's own access rules then apply to the traffic.

### Request Flow

```mermaid
sequenceDiagram
    participant C as Caller
    participant R as Router
    participant W as llmesh-client
    participant L as llama.cpp

    C->>R: POST /v1/chat/completions
    R->>R: validate API key
    R->>R: queue + schedule job
    R->>W: WebSocket "job" (JSON)
    W->>L: POST /v1/chat/completions (SSE)
    L-->>W: SSE stream of tokens
    W-->>R: WebSocket "chunk" messages
    R-->>C: SSE stream
    R->>W: WebSocket "cancel" (on client disconnect)
```

### Scheduling Strategy

The router dispatches requests to available clients using **client-centric affinity scheduling**:

1. **Owner affinity** — a client prefers requests submitted by the same user (user will have their own requests processed first)
2. **Priority tier** — requests can be tagged `high`, `normal`, or `low`
3. **FIFO** — within the same tier, oldest first

Affinity is a soft preference: by default any client can serve any user's requests once its owner's queue is clear. Hard boundaries come from access management (see *Sharing capacity* and *Policies* below):

- To keep a client serving only its owner, set its sharing to **Private** on the **Clients** page.
- To keep someone's requests on their own hardware, add a deny policy on `client.use` for clients they do not own.

A request that no connected client may serve is refused with a 503 rather than spilling onto hardware it is kept off, and `/v1/models` lists only what the calling key can reach. If the client goes offline while the request is queued, the request waits for it until it times out. The per-user send and receive isolation switches of earlier releases were converted to exactly these policies on upgrade.

Model aliases allow multiple clients serving different implementations of the same model to be addressed by a single logical name (e.g., `gpt-4o` → `unsloth/qwen3-30b` or `llama3.1:70b`).

An alias can also shape the requests sent to it. From the Dashboard, open **Behaviour** next to an alias to set:

- **Instructions**, sent before the caller's own system prompt.
- **Settings** such as `temperature`, as defaults or fixed. A fixed setting replaces what the caller sends; a fixed `max_tokens` is a ceiling.
- **An answer format**: one label from a list, or JSON that follows a JSON Schema. Requests with tools are refused.
- **Checking**: answers are held back until they pass the format, with up to three more tries, on another of the alias's models if one is online. If none passes, the caller gets a 502.

A key created with an alias's exact name under *Only these models* can reach the alias's models only through it. The Help page has the details.

To send a request to one particular client, ask for `model@owner/client`, for example `qwen3@thomas/gpu-box`, where `client` is the name of its client token. The owner can be left out when the client is your own or no other client you can use has that name. This works with aliases and `any` as well. The request goes to that client or nowhere: it waits if the client is busy, gets a `503` if the client is offline, and retries stay on it. Sharing rules, reserved slots and model access apply as usual. These names are not listed by `/v1/models`.

An alias pointing at several *different* models is also a **fallback chain**. Each target carries a preference tier, ordered from the Dashboard under **Aliases**: a request goes to the most-preferred tier that has a free slot at that moment, and spills to the next while the one above is busy or has no worker online. That is how local hardware overflows to a paid API only under load. Targets sharing a tier are load-spread rather than ordered — the behaviour every alias had before tiers existed, and new targets land in tier 0, so upgrading changes no routing decision. Retries re-resolve the alias, so a failing model cannot trap a request on itself.

---

## Keys and your endpoint

llmesh uses two kinds of secret, for two different jobs. The prefix tells them apart.

| | **API key** | **Client token** |
|---|---|---|
| Looks like | `sk-alice-…` | `ct-alice-…` |
| Who uses it | People and apps **sending** requests (agents, scripts, SDKs) | Worker machines **doing** the inference (a GPU box, a cloud-API bridge) |
| Direction | App → router, over HTTPS | Worker → router, over WebSocket |
| Where it goes | The `Authorization` header of each API call | The `router_token` field of a worker's `config.yaml` |
| Created on | **API Keys** page | **Clients** page |

In short: an **API key (`sk-`)** lets someone ask llmesh for an answer; a **client token (`ct-`)** lets a machine offer to produce answers.

**Your API endpoint** is the single base URL your apps point at:

```
https://<your-router-host>/v1
```

That host resolves in this order: an admin override set in the portal (**Settings → General → Public address**), then the `host` value from the router's `config.yaml`, then the address your browser used to reach the portal (auto-detected, honouring `X-Forwarded-Host` when the router runs behind a trusted proxy). Set it explicitly in the portal when the portal is reached over a different hostname than clients use. The portal shows the exact URL at the top of the **API Keys** page, and the WebSocket URL workers use (`wss://<host>/ws/client`) under **Add a client** on the **Clients** page. (Links in email use only the first two.) Everything else hangs off the base URL — `/v1/chat/completions`, `/v1/messages`, `/v1/responses`, `/v1/models`.

```bash
curl https://<your-router-host>/v1/chat/completions \
  -H "Authorization: Bearer sk-yourkey" \
  -H "Content-Type: application/json" \
  -d '{"model":"llama3.2:3b","messages":[{"role":"user","content":"hi"}]}'
```

The in-app **Help** page (`/portal/help`) has the full reference: SDK snippets, the Anthropic and Responses endpoints, priority tiers, model aliases, tool calling, and the end-to-end request flow.

---

## Deployment

### 1. Router

The router runs on your server and exposes the API endpoint.

**Configure**

```bash
cp router/config.yaml.example router/config.yaml
```

Edit `router/config.yaml`:

```yaml
name: "llmesh"              # brand name shown in the portal
host: "llmesh.example.com"  # public hostname (used in admin UI client setup instructions)
server:
  port: 53002
```

| Field | Required | Default | Description |
|-------|----------|---------|-------------|
| `name` | No | `llmesh` | Brand name shown in the portal |
| `host` | No | auto-detected | Public hostname shown in the portal and written into generated client configs. Optional: when unset it is auto-detected from the request, and an admin can override it in the portal (Settings → General). |
| `server.port` | No | `53002` | Port the router listens on |
| `server.max_request_mb` | No | `8` | Max inbound request body size in MiB. Raise to accept multimodal requests (base64 images/audio); clamped to 15 so a body that clears ingress still fits the client WebSocket frame limit. |
| `server.trust_proxy_headers` | No | `false` | Believe `X-Forwarded-For`, `-Proto` and `-Host`. Set only when a reverse proxy in front of the router sets them. |
| `server.trusted_proxy_hops` | No | `1` | With `trust_proxy_headers`, how many proxies in a row add to `X-Forwarded-For`. The caller's address is that many entries from the right; anything further left was sent by the caller and is ignored. Set `2` for a CDN in front of nginx, for example, or every caller appears to be the CDN. |
| `timeouts.ttft_minutes` | No | `15` | How long a request may wait for a worker to first report in, queueing included. |
| `timeouts.activity_minutes` | No | `5` | How long a worker may go silent before its request is given up on (or, for a non-streaming request, retried). Workers report in at least once a minute while they work. |
| `timeouts.batch_minutes` | No | `60` | The longest one non-streaming answer may take, counted from the worker's first report. The request then fails and is not retried. |
| `timeouts.lease_minutes` | No | `20` | When a dispatched job's slot is reclaimed. Keep it at or above `ttft_minutes` + `activity_minutes`. |
| `timeouts.keep_alive_seconds` | No | `15` | Interval of keep-alive comments to streaming callers. |
| `timeouts.queue_max_depth` | No | `0` | Queued requests allowed before new ones get a 429. `0` is no limit. |
| `request_log.keep_days` | No | `30` | How long the timings of each request are kept for the **Performance** page. `0` keeps none and deletes what is there. Prompts and answers are never kept. |

**Start**

```bash
docker compose up -d
```

The state database (admin users, API keys, client tokens, aliases, sign-in settings, audit log) is an embedded SQLite file created automatically on first run. It is mounted as a volume and persists across container restarts. Audit log entries are kept for a year. The file is readable only by its owner (and its group, for a file an earlier release created). A legacy `state.json` from older releases is imported automatically on first startup.

**First-run setup**

Navigate to `http://[HOST]:[PORT]/` (the root redirects to the portal at `/portal`). On first run you are redirected to the setup wizard to create the initial admin account. All credentials are managed via this UI — there are no credentials in `config.yaml`.

From the admin dashboard you can:
- **Clients** → Create client tokens (needed to configure each `llmesh-client` or `llmesh-shim`); also shows your worker connection URL and manages model aliases
- **API Keys** → Create API keys (needed by callers to authenticate requests); shows your API endpoint URL
- **Teams** → Teams own API keys and clients together. Admins create, disable, and delete teams; maintainers manage members; members share the team's keys and usage
- **Settings** → Manage users and their roles, define custom roles, configure sign-in methods, set per-model token pricing, and see your own sessions
- **Help** → Full API reference and setup guide

**Roles**

Access is granted by roles, each a named set of permissions. The built-in roles are *owner* (everything), *admin* (everything except changing owners), *operator* (clients, aliases, queue, pricing), *auditor* (read-only, including the audit log), *member* (own keys, clients, usage, and jobs), and *viewer* (own usage only). Within a team, *team maintainer* and *team member* apply to that team's keys, clients, and usage. Admins can define custom roles from the permission catalogue under **Settings → Roles**, but only with permissions they hold themselves. The same rule governs everything that hands out power: you can only grant or remove a role, change an account, or write an allow policy if you hold what that carries (beyond what every member has), and no policy may leave every owner unable to manage users, roles, and policies. On upgrade every existing admin becomes an owner and every member stays a member.

**Sharing capacity**

Each client on the **Clients** page has a Sharing control with three settings:

- **Private** — only you (or, for a team's client, the team) can use it.
- **Share when idle** — others can use it, but only while you are not: while any of your own jobs is running on it, nobody else's starts.
- **Shared** — others can use it any time; your own requests still go first. This is the default, and what every client did before.

*Advanced* narrows who it is shared with (users, `team:<id>`, `role:<id>`), caps how many jobs any one other person can run on it, and keeps slots back for you on every model; per-model reservations are in the model rows above it. Who may use a client at all is still subject to the router's access rules, and the old per-user isolation switches on the Users tab now write such rules.

**Model access**

Which models a caller may use is set under **Settings → Model access** as allow and deny rules over model names (patterns like `gpt-*`), for everyone or for particular users, teams, or roles. Deny wins over allow. Every router starts with one rule allowing everyone every model. A request for a model the caller may not use gets `403` with the rule that refused it, `/v1/models` lists only what the caller may use, and an alias is usable if one of its targets is — and then only ever routes to a target the caller may use.

An API key can be restricted further when it is created, to some models and some endpoints. A restriction only narrows what the key's owner can already do. Keys owned by a team act as the team.

**Policies**

Under **Settings → Policies** admins can write rules beyond model patterns: JSON with a subject, actions, a resource, and an optional condition over attributes — who is asking (roles, teams, attributes such as `department`), what they are using (for models: context size, modalities, whether a local client, a shim, or an upstream router serves it, and whether it is billed), and the request (time, source address, endpoint). A deny rule always wins; a condition that reads an attribute a request lacks never grants access and never lets anyone past a deny. The simulator answers "can this user do this, and which rule decides", and can replay the last day's requests against a draft to show what it would change before you save it. Recently refused requests are listed below.

**Sign-in methods**

Username and password always works. Four alternatives can be added under **Settings → Sign-in**, and each appears on the login page only once an admin has configured *and* enabled it — a router with none set up shows exactly the login form it always did.

| Method | What an admin configures | What a user does |
|---|---|---|
| **GitHub** | An OAuth app's client ID and secret (github.com/settings/developers → OAuth Apps). The page shows the exact callback URL to register. | Links their own GitHub account under **Settings → Account**, then signs in with **Continue with GitHub**. |
| **Google** | An OAuth client ID and secret (Google Cloud console → APIs & Services → Credentials → OAuth client ID, type *Web application*). Same callback URL treatment. | Links their own Google account under **Settings → Account**, then signs in with **Continue with Google**. |
| **OpenID Connect** | An issuer URL, display name, client ID and secret, and token authentication method for any OIDC provider (Zitadel, Keycloak, Authentik, Entra ID). The provider's endpoints are read from its discovery document when you save. Same callback URL treatment. | Links their own account under **Settings → Account**, then signs in with **Continue with** *display name*. |
| **Email link** | An SMTP relay (host, port, transport security, From address, optional credentials), with a **Send test** button that reports the relay's own error. | Adds an address under **Settings → Account** and confirms it by following the link sent to it, then requests a sign-in link from the login page. |

New passwords must be 8 to 72 characters; shorter ones set earlier keep working. After 15 failed password attempts on one account, further attempts are held to one a minute, except from an address where that account is already signed in. Sign-ins and failed attempts are recorded in the audit log.

Email links always use the address set under **Settings → General → Public address**, or `host` in `config.yaml`. With neither set, no links are sent and the page says so.

All four are ways to reach an existing account, and by default never a way to obtain one (OpenID Connect can be set to create accounts; see below). A provider account nobody has linked and an address nobody has verified are both refused, and neither creates a user — accounts are still made by an admin under **Settings → Users**. Each identity belongs to one account: a second claim on the same provider account or the same verified address is rejected. A user may link several providers; any of them then signs them in.

Each provider is matched on its immutable account id — GitHub's numeric user id, Google's OpenID Connect subject — and never on a handle or an address. Both of those can change, and once changed someone else can take them; a Google address in particular can be reassigned by a Workspace admin, and matching on it would hand over the llmesh account along with the mailbox. The handle or address is stored only to display, and is refreshed on each sign-in.

The scopes requested are the minimum that identifies an account: `read:user` from GitHub, `openid email` from Google, `openid email profile` from an OIDC provider. None grants the router access to repositories, mail, or files.

For OpenID Connect, the stored identity is the issuer and subject together, since a subject is only unique within its issuer. Pointing the router at a different issuer therefore detaches every existing link rather than letting whoever holds the same subject at the new provider sign in to them; users link again. The discovery document must name the issuer you entered, and every endpoint must be HTTPS (plain HTTP is accepted only on a loopback host, for a provider under development). The flow always uses PKCE.

To use **Zitadel**: in your project, create an application of type *Web* with the *Code* flow, add the callback URL shown on the settings page as a redirect URI, and choose *Basic* or *Post* authentication. Enter your instance URL (e.g. `https://your-instance.zitadel.cloud`) as the issuer, the application's client ID and secret, and pick the matching method (`client_secret_basic` for Basic, `client_secret_post` for Post).

**Access control from the identity provider.** Setting a *roles claim* on the OpenID Connect card hands the decision of who may sign in to the provider:

- A sign-in whose roles include none of the provider roles in the *role mapping* is refused, linked or not.
- With *Create an account on first sign-in* on, a permitted identity seen for the first time gets an account, named from its username at the provider. Provisioning requires a roles claim, so it never opens the router to everyone who can register at the provider.
- Accounts created this way are **managed** (marked *SSO* under **Settings → Users**). Their roles follow the provider on every sign-in, they cannot sign in by password, email link, or another provider, and their role cannot be changed in the portal. **Take over** sets a password and hands the account back to llmesh, which is the recovery path if the provider is gone.
- Accounts created in llmesh and linked afterwards keep the role set here, so a break-glass admin's rights never depend on the provider. They are still refused at the OIDC button without a role.
- The last active owner or admin never loses that role to the provider.

Changes at the provider take effect at the user's next OIDC sign-in. A portal session already open lasts until it expires (24 hours), and API keys and client tokens keep working until the user is disabled here. Disabling a user in llmesh cuts off all of those immediately. Model access, priority, and concurrency are still set in llmesh.

For Zitadel: create roles such as `llmesh-user` and `llmesh-admin` in the project and grant them to users, enable *Assert Roles on Authentication* on the project, set the roles claim to `urn:zitadel:iam:org:project:roles`, and map the roles (`llmesh-user=member`, `llmesh-admin=admin`). Enabling *Check authorization on Authentication* as well makes Zitadel itself refuse users with no role.

The **role mapping** (`provider-role=llmesh-role`, one per line) can grant any llmesh role the admin saving it could grant directly, custom roles included. The member and admin role fields of earlier releases are folded into it; a **groups claim** with a **team mapping** (`group=team-id`) puts managed accounts in the mapped teams and takes them out when the group goes; an **attribute mapping** (`claim=attribute`) copies claims such as `department` into the attributes policies read. With **Revalidate every N minutes** set, llmesh re-checks managed accounts with the provider using a refresh token and disables any the provider has deactivated or stripped of every mapped role — which ends their sessions and stops their API keys and clients at once. An account disabled this way is restored when the provider lets it sign in again; one an admin disabled is not.

**Machine accounts.** A service account at the provider (a Zitadel service user, for example) can sign in without a browser by posting its access token to `POST /portal/api/token-login` as `Authorization: Bearer <token>`. The reply sets the session cookie and returns the `csrf_token` that portal form posts need. This is off by default:

- OpenID Connect sign-in must be on, and the account's subject must be listed under *Machine accounts allowed to sign in with a token*. An empty list refuses everyone. A subject is stored with its issuer in front (`https://your-instance.zitadel.cloud#312345678901234567`), so entries stop matching if you change the issuer.
- The account's role comes from the roles claim if it grants a mapped role, otherwise from *Role for machine accounts*. With neither, the sign-in is refused. For Zitadel to send roles for a service user, request the scope `urn:zitadel:iam:org:projects:roles` (with `urn:zitadel:iam:org:project:id:<project-id>:aud`) when getting the token.
- The first sign-in creates a managed account; *Create an account on first sign-in* is not needed. A disabled account is refused.
- A refused attempt is recorded in the audit log with the full subject, which is what to paste into the list.

The provider's userinfo endpoint says whose token it is but not which application it was issued to, so llmesh cannot check a token's audience. A listed subject can sign in with any access token the provider issued to it; list accounts used only by machines, not people.

For scripts, a [portal token](#portal-tokens) is simpler and can do less. Token sign-in keeps working as described here.

An address is only a sign-in identity once its owner has followed a link sent to it, so claiming someone else's gets you nothing. Sign-in links last 15 minutes, work once, and are invalidated by requesting another or by changing the address. Requesting one tells you nothing about whether the address has an account here.

OAuth client secrets and the SMTP password are stored in the state database in plaintext. None is ever rendered back into the portal — each form shows only whether a secret is stored, and leaving its field blank keeps it. Protect the database file accordingly.

---

## Webhooks

Under **Settings → Webhooks**, the router can post events to a chat channel, an alerting service or your own program: a client going offline, a model nobody serves any more, a model that keeps failing, a budget running out, and, if you ask for it, every audit log entry.

- **Formats:** signed JSON, or a one-sentence message for Slack, Mattermost, Google Chat or Discord.
- **Delivery:** events are stored until delivered, so a restart loses none. A failed one is tried 6 times over about 2½ hours. A receiver may see an event twice, with the same `id`.
- **Signing:** JSON events follow [Standard Webhooks](https://www.standardwebhooks.com), so its libraries can check them.
- **Addresses:** they are kept as secrets, and the portal shows only the host. Private addresses work, so a receiver can be on your own network; link-local ones (`169.254.0.0/16`, `fe80::/10`) and the metadata addresses clouds use elsewhere are refused, because cloud machines serve credentials there. Prefer `https`: an `http` address sends events in the clear.
- **Who:** the `settings.manage` permission is needed to see or change them.

The portal's **Help → Webhooks** page lists each event with its fields.

## Cost tracking

llmesh records prompt and completion tokens per hour, keyed by user, API key, and model. Set a token rate for a model under **Settings → Pricing** and the Dashboard's usage chart gains a **Cost** view, broken down by model, user, or key like every other metric.

Rates are entered per million tokens, input and output separately, and are applied **at read time**. Setting a rate therefore prices that model's whole history, not just its future requests — so you can put a figure on traffic that ran long before anyone thought about billing. The trade-off is that editing a rate moves historical totals; there is no frozen ledger.

When a backend reports how many prompt tokens it served from a prompt cache, that count is kept too, and an optional **cached input** rate prices those tokens separately, as most providers do. Left blank, cached tokens cost the input rate. Usage recorded before this existed counts as uncached.

Each rate is tagged with a **basis**, and this is the part that matters:

| Basis | Meaning |
|---|---|
| `charged` | A provider actually bills you this. Real money. |
| `estimated` | A figure you modelled yourself — the usual case for local models, whose true cost is electricity and amortised hardware. |

The two are **never added together**. Totals always report them side by side, because a modelled number summed into a real invoice produces something that is neither. New rates default to `estimated`, so llmesh never claims a charge it cannot substantiate.

Requests on a model with no rate contribute nothing to cost, and are counted separately and shown as *N requests unpriced* beside the totals — an incomplete figure should look incomplete. Models appear in the pricing table if they are configured, currently served, **or** merely present in usage history, so a model you have since retired can still be priced.

Currency is a display label only (default `USD`). llmesh applies no conversion, so use one currency across every rate or the totals will silently add unlike amounts.

### Budgets

A budget limits the tokens or the cost of an API key, or of a user or team across all the keys they own, per calendar day and per month. Every limit is optional and blank by default, so nothing changes until you set one; `0` allows nothing.

| Budget of | Set on | By |
|---|---|---|
| API key | **API keys** | Anyone who can manage the key |
| User, for their own keys | **Settings → Users** | Admins and owners (the `budget.manage` permission) |
| Team, for the team's keys | **Teams** | Admins and owners (the `budget.manage` permission) |

A key's budget guards against a runaway program, since its owner can raise it. To hold a person to a limit, set one on the user and on any team whose keys they use. Changes are audited.

- Days and months are in **UTC**.
- Budgets are checked when a request arrives. **Requests already accepted run to their end, so a budget can be overrun by what is in flight.**
- At the limit, requests get a 429 with the code `insufficient_quota`, a message saying which limit was reached and when it resets, and `Retry-After`.
- Cost uses the rates above, charged and estimated together. A model with no rate counts towards token limits only, and stays usable when a cost limit is reached; an alias falls back to its targets that are free.
- When a backend reports no usage, or the caller hangs up early, tokens are estimated from the length of the text. A request that joined an identical one adds nothing.
- Usage counts as soon as a request ends and is kept across restarts. A crash can lose the last 30 seconds of it.

---

### Portal tokens

A portal token lets a script use the portal's HTTP API without a session. Create one under **Settings → Account**, choosing its permissions and an expiry of up to 365 days. It is stored hashed, shown once, and can be revoked there.

```bash
curl https://[HOST]/portal/api-keys \
  -H "Authorization: Bearer $LLMESH_PORTAL_TOKEN" \
  -d label=ci -d expires_days=30
```

- A token acts as the user who made it. Every request needs a permission that the token has **and** its owner still has. Disabling the owner stops their tokens.
- No token can create or change portal tokens, passwords, sign-in methods, roles, policies, users, teams or router settings.
- API keys and clients that a token creates outlive it.
- Answers are JSON, and errors are `{"error": "..."}` with a 4xx or 5xx status. No CSRF token is needed, but a request that also carries a session cookie is treated as a browser's: its token is ignored.
- The audit log names the token, as in `alice (token ci)`.

Tokens work on these endpoints only. **Help → Portal tokens** also lists their fields.

| Endpoint | Permission |
|---|---|
| `GET /portal/api/usage` | `usage.view` |
| `GET /portal/api/perf` | `usage.view` |
| `GET /portal/api/performance` | `usage.view` |
| `GET /portal/api/requests` | `usage.view` |
| `GET /portal/api/jobs` | `job.view` or `client.manage` |
| `GET /portal/api/connections` | `client.view` |
| `GET /portal/api/logs` | `settings.view` |
| `GET /portal/api/audit` | `audit.view` |
| `GET /portal/api-keys` | `key.view` |
| `POST /portal/api-keys` | `key.create` |
| `POST /portal/api-keys/revoke` | `key.manage` |
| `POST /portal/api-keys/budget` | `key.manage` |
| `POST /portal/api-keys/priority` | `key.limits` |
| `POST /portal/api-keys/max-concurrent` | `key.limits` |
| `GET /portal/clients` | `client.view` |
| `POST /portal/clients` | `client.create` |
| `POST /portal/clients/revoke` | `client.manage` |
| `POST /portal/clients/owner-slots` | `client.share` |
| `POST /portal/clients/sharing` | `client.share` |
| `POST /portal/jobs/cancel` | `job.cancel` or `client.manage` |
| `POST /portal/queue/cancel` | `queue.cancel` |
| `POST /portal/model-aliases` | `alias.manage` |
| `POST /portal/model-aliases/reorder` | `alias.manage` |
| `POST /portal/model-aliases/behaviour` | `alias.manage` |
| `POST /portal/model-aliases/delete` | `alias.manage` |
| `POST /portal/settings/pricing` | `pricing.manage` |
| `POST /portal/settings/pricing/delete` | `pricing.manage` |
| `POST /portal/budgets/owner` | `budget.manage` |

---

### 2. Client

The client runs on any machine with llama.cpp and connects back to the router. Run one client per machine.

**Configure**

```bash
cp client/config.yaml.example client/config.yaml
```

Edit `client/config.yaml`:

```yaml
router_url: "wss://llmesh.example.com/ws/client"  # WebSocket URL of the router
router_token: "ct-admin-xxxxxxxxxxxxxxxx"           # client token from router admin UI
# max_concurrent: 4                                 # optional — omit to auto-detect from llama.cpp slots
# local_api_addr: ":8089"                           # optional — local OpenAI-compatible endpoint (see below)
models:
  - endpoint: "http://host.docker.internal:8080"    # name auto-detected from this endpoint
  - name: "unsloth/qwen3-30b-a3b"                    # or set the name explicitly
    endpoint: "http://host.docker.internal:8081"
    # context_size: 32768                           # optional: context window, for backends that report none
    # chat_template: "..."                          # optional: sent per request; llama.cpp ignores it
    # api_key: "sk-backend-key"                     # optional: sent as Authorization: Bearer to this endpoint
    # headers:                                      # optional: extra headers sent to this endpoint
    #   x-api-key: "gateway-token"
    # modalities: ["vision"]                        # optional: declare non-text input this backend accepts
    #                                               # (auto-detected from llama.cpp /props when omitted)
```

| Field | Required | Default | Description |
|-------|----------|---------|-------------|
| `router_url` | Yes | — | WebSocket URL of the router (`wss://` for TLS, `ws://` for plain). An `https://` or `http://` address works too, and one with no path gets `/ws/client`, so the router's own address is enough |
| `router_token` | Yes | — | Client token created in the router admin UI |
| `max_concurrent` | No | auto | Max simultaneous inference jobs across router and local requests combined. When omitted, auto-detected from llama.cpp's reported slot count (falls back to 1; models on the same endpoint share its slots). Set explicitly to override. |
| `local_api_addr` | No | — | Bind address for a local OpenAI-compatible HTTP endpoint. When set, the client listens on this address and accepts `POST /v1/chat/completions` and `GET /v1/models` directly, routing to the appropriate llama.cpp backend without going through the router. Local requests share the same concurrency pool as router-dispatched jobs and take priority when slots are contested. The client tells the router how many slots local requests are using, so the router sends jobs to other clients meanwhile, and hands back any job that local requests leave no slot for so it runs elsewhere rather than waiting (routers from before this change do not support it, and there the job waits for the slot). It works whether or not the router can be reached. Useful for other processes on the same host that want low-latency direct access. Browser requests (any `Origin` header) are refused, chat completions must be sent as `application/json`, and without `local_api_token` the endpoint only answers to a `Host` of localhost or an IP address. Example: `":8089"` |
| `shutdown_drain` | No | `60s` | On SIGTERM or Ctrl-C, how long to let jobs in flight, and requests to the local API, finish before handing the rest back to the router to run elsewhere. The router sends no new jobs meanwhile. A second signal stops at once; `0s` hands jobs back immediately. Give the process manager at least this long before it kills the client (Docker's default is 10s; the compose file allows 90s). Needs a router that supports draining; with an older one jobs are handed back at once. |
| `models[].name` | No | auto | Model name as callers will request it. When omitted, auto-detected from the endpoint's `/v1/models` and re-checked while connected. |
| `models[].endpoint` | Yes | — | HTTP base URL of the llama.cpp server for this model. A path prefix is kept, and a trailing slash or `/v1` makes no difference. The client checks it every 15 seconds while connected: a backend that is not ready is not offered to the router, one that misses three checks in a row (while it has no requests running) is withdrawn, and it is offered again as soon as it answers. A model whose requests fail three times in a row is also withdrawn, for 30 seconds at first and doubling up to 10 minutes while it keeps failing. |
| `models[].context_size` | No | auto | Context window in tokens, advertised to the router. When omitted, read from llama.cpp's `/props`, or from `/v1/models` where a server reports it there (vLLM's `max_model_len`). Set it for backends that report none, such as MLX's server, or to advertise a different limit. The router shows it for the model and refuses a prompt it estimates to be longer than every client's window. |
| `models[].max_concurrent` | No | auto | Limit on this model's jobs, below the client's total. When neither this nor the top-level `max_concurrent` is set, each model is limited to the slots its own endpoint reports, so a one-slot server is not sent the share of a four-slot one beside it. |
| `models[].chat_template` | No | — | Jinja chat template sent as `chat_template` with each request, for backends that accept one per request (vLLM with `--trust-request-chat-template`). llama.cpp ignores it: start `llama-server` with `--chat-template` or `--chat-template-file` instead. |
| `models[].api_key` | No | — | Sent to the endpoint as `Authorization: Bearer <key>` on every request. Use for backends that require authentication (vLLM, LM Studio, llama.cpp `--api-key`, hosted OpenAI-compatible servers). |
| `models[].headers` | No | — | Map of extra HTTP headers sent to the endpoint on every request (e.g. a gateway needing `x-api-key` or tenant routing). A header set here overrides one llmesh would otherwise send, including `Authorization`. |
| `models[].modalities` | No | auto | Non-text input types this backend accepts, e.g. `["vision"]` or `["vision", "audio"]`. Auto-detected from llama.cpp `/props` when omitted. Set explicitly for backends that don't report capability (vLLM, hosted servers) so the router routes image/audio requests here. |

The `router_token` must be created first in the router's admin UI under **Clients**.

### Multimodal input (images / audio)

Image and audio content parts (OpenAI `image_url` / `input_audio`, Anthropic `image` blocks) pass through the router to the backend unchanged, so a vision- or audio-capable backend works without extra configuration. Two things make it reliable:

- **Body size** — base64 media easily exceeds a text-only budget, so raise `server.max_request_mb` on the router if needed (default 8 MiB).
- **Routing** — the router sends a request carrying non-text parts only to a client whose model advertises that capability. Capability is auto-detected from llama.cpp `/props`; set `models[].modalities` explicitly for backends that don't report it. A client that advertises nothing is treated as unknown and never excluded, so existing setups keep working. When every connected client for a model is known to lack the required modality, the request is rejected up front with `unsupported_modality` rather than dispatched and failed.

**Start**

```bash
docker compose -f docker-compose.client.yml up -d
```

`host.docker.internal` resolves to the Docker host — use this to reach llama.cpp servers running on the same machine outside Docker.

### Prompt caching

Prompt caching is handled at the backend, not the router, and it already works with no extra configuration:

- **KV / prefix reuse:** the client sends `cache_prompt` to the backend, so llama.cpp (and engines like [ds4](https://github.com/antirez/ds4), which keeps a disk-persistent KV cache) reuse computation for shared prefixes automatically. The router remembers which prompts it sent where, and by default prefers the client that has seen the longest part of a prompt's beginning. If that client is busy and its backend has reported reusing prompts, the request may wait for it, for no longer than a free client would need to evaluate the difference and at most 20 seconds. Both, and how strongly they act, are under **Settings → Optimization**, and each client's share of prompt tokens served from cache is on the **Clients** page.
- **Text that changes between requests:** an ID or time near the start of the system prompt stops a backend reusing anything after it. Turn it off in the tool that adds it if you can, or list how such lines begin under **Drop system prompt lines starting with**.
- **Usage reporting:** when a backend reports cache token counts, the router surfaces them in the response `usage` object in each API's own shape (OpenAI `prompt_tokens_details.cached_tokens`, Anthropic `cache_read_input_tokens` / `cache_creation_input_tokens`, Responses `input_tokens_details.cached_tokens`). Backends that report nothing leave the usage object unchanged.

Anthropic-style `cache_control` markers on message blocks pass through to the backend untouched, but the router does not interpret them; caching is driven by the backend's own prefix matching.

### Shortening tool results

Agents resend their whole history with every request, and most of it is tool output. Three options under **Settings → Optimization** shorten it, all off by default because they change what the model sees:

- **Clear the oldest near the context limit:** past 80% of the largest window that could serve the request, the oldest results become a short note. The newest five always stay. Both numbers can be changed.
- **Replace repeats with a reference:** a result identical to an earlier one in the same request becomes a note naming that call. Results under 2,000 characters are left alone, unless you set another length.
- **Remove whitespace from JSON:** only for results that are JSON as a whole.

All three give the same text for the same history, so backends can keep reusing a prompt. Only clearing changes earlier text, in steps of a quarter of that limit. The settings page shows what each would have saved on a sample of your own requests, so check there before switching one on.

### Response cache

Off by default, under **Settings → Optimization**. When a user sends exactly the same request again within the time set there (10 minutes at first), the router returns the earlier answer without running it. It suits scripts and tests that repeat themselves. Leave it off while comparing models or measuring speed.

- **Which requests:** those with `temperature: 0`. Any other can ask for it with `Cache-Control: max-age=<seconds>`.
- **Opting out:** `Cache-Control: no-cache` answers afresh and stores that answer. `no-store` leaves the cache out of it.
- **Seeing it work:** responses carry `X-Cache: HIT` or `MISS`, and a hit has its `Age` in seconds.
- **What is kept:** complete answers only, up to 64 MB in memory unless you set another size, never on disk and never shared between users. A repeat uses no tokens and counts towards no budget.

---

### 3. Shim (optional)

Run a shim instead of (or alongside) a client when you want to expose an external API — OpenAI, Anthropic, any OpenAI-compatible server, or a local shell command — through the same router endpoint. No GPU required.

```bash
cp shim/config.yaml.example shim/config.yaml
```

Edit `shim/config.yaml` to point each model at a backend, then pass API keys via the environment:

```yaml
router_url: "wss://llmesh.example.com/ws/client"
router_token: "ct-admin-xxxxxxxxxxxxxxxx"   # client token, same as a client uses
models:
  - name: "gpt-4o"
    context_size: 128000
    backend:
      type: http
      url: "https://api.openai.com"
      format: openai           # or: anthropic
      auth_type: bearer
      auth_value: "${OPENAI_API_KEY}"
```

```bash
export OPENAI_API_KEY=sk-...
docker compose -f docker-compose.shim.yml up -d
```

The shim authenticates with a **client token** (`ct-`) exactly like `llmesh-client` — they are interchangeable from the router's point of view. Full field reference (HTTP backends, command adapters, the adapter protocol) is in the **Help** page and the `llmesh-shim(1)` man page.

---

## Monitoring inference performance

Every completed request is timed, so you can see how fast the mesh actually is and which machine is pulling its weight. Five measures are tracked:

| Measure | What it means |
|---------|---------------|
| **Token generation speed** | Tokens generated per second — the number a user feels as "how fast is it typing" |
| **Prompt processing speed** | Prompt tokens evaluated per second (prefill). Excludes tokens served from cache, which were never evaluated |
| **Time to first token** | From dispatch to a worker to the first output, which for a model that thinks or calls tools is its reasoning or the call. Excludes queue wait, which is reported separately, so the two sum to what the caller waited. Streaming requests only |
| **Queue wait** | How long the request sat waiting for a free worker slot |
| **End-to-end duration** | Acceptance to final token — queue wait, prompt evaluation, and generation combined |

Where the numbers come from, in order of preference:

1. **The backend's own timings.** The client asks llama.cpp for its `timings` object and forwards it. These exclude queueing and network transit, so they measure the model rather than the mesh, and they are the only source that works for non-streaming requests (a batch response arrives as a single chunk, so there is no first-token signal to observe from outside).
2. **The router's observation.** Failing that, the router uses dispatch → first token as prompt evaluation and first token → done as generation. This works for any backend that does not report its own timings — every shim, and any llama.cpp too old to report them — but only while streaming. A server that sends its answer all at once, or withholds the reasoning it generated, gets no speed at all, because its output does not show when generation began.

The portal marks a figure as approximate when some of its samples came from the second path.

**On the Performance page.** This is the detailed view: the last hour by the minute, up to 30 days in 8-hour steps.

- Charts of generation speed, first token, queue wait, prompt speed, response time, and attempts by how they ended. Each shows the median and the slowest 5%, or one median line per model or client.
- Tables by model, by client, by prompt size, and by how many jobs the client was running at once. The last one shows what sharing a machine costs in speed.
- The requests behind the figures, slowest or latest first. Click a point on a chart to list only that period, or export up to 100,000 rows as CSV.

It reads the **request log**, which has one row for every attempt, so a request that was retried has several. A row holds the request ID, model, client, user, key name, timings, token counts and outcome, but no prompt or answer. Rows are kept for `request_log.keep_days`, and never more than 500,000. The same line goes to the router's own log as `hub: attempt finished`. Members see their own requests without client names.

**On the other pages.** The **Dashboard** carries a summary row (generation speed, prompt eval speed, average TTFT, average queue wait) and adds *Generation speed*, *Prompt speed*, and *First token* to the chart's metric selector, grouped by model, user, or key over 24h/7d/30d/90d. The **Clients** page breaks the last 24 hours down per machine and per model on that machine, which is how you spot a box that has thermally throttled or loaded the wrong quantisation. Members see only their own requests; admins see everything.

Speeds are aggregated as total tokens ÷ total time rather than as a mean of per-request rates, so a three-token reply cannot weigh as heavily as a 4k-token one.

**In Prometheus.** `GET /metrics` (unauthenticated, so scrapers need no credentials) exposes p50/p95/p99 over a rolling 10-minute window:

```
llmrouter_prompt_tokens_per_second{quantile="0.5",model="..."}
llmrouter_generated_tokens_per_second{quantile="0.5",model="..."}
llmrouter_ttft_seconds{quantile="0.5",model="..."}
llmrouter_queue_wait_seconds{quantile="0.5",model="..."}
llmrouter_job_duration_seconds{quantile="0.5",model="..."}
```

Hourly aggregates are kept in the state database for 90 days, matching token usage. They hold sums, counts, and maxima rather than individual samples, so the table stays a few rows per hour no matter the request volume — which is why the Dashboard and Clients pages report averages alongside worst-case figures. Percentiles come from the request log and `/metrics`.

Figures are kept under the name of the user or team, and stay after it is deleted. If the name is used again, the new account sees only what it has done since, and its budgets start unspent; people who may see everyone's usage still see all of it. If the old account was active or deleted within the same hour, the new one's hourly charts begin with the next hour.

---

## Build from source

```bash
git clone https://github.com/thomasteoh/llmesh && cd llmesh
docker compose build                                # router
docker compose -f docker-compose.client.yml build   # client
docker compose -f docker-compose.shim.yml build      # shim
```

---

## Run as a service

To have llmesh start automatically with the machine, run it under your init system.

### Docker

The compose files already set `restart: unless-stopped`, so a container started with `docker compose up -d` is restarted on failure **and** brought back after a reboot — provided the Docker daemon itself starts on boot:

```bash
sudo systemctl enable --now docker
```

No further configuration is needed for the Docker deployment.

### systemd (Linux)

For binaries built from source, run each role as a systemd service. The example below assumes the binary is installed at `/usr/local/bin/`, config under `/etc/llmesh/`, and a dedicated `llmesh` user. Create `/etc/systemd/system/llmesh-router.service`:

```ini
[Unit]
Description=llmesh router
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/llmesh-router -config /etc/llmesh/router.yaml -state /var/lib/llmesh/state.db
Restart=on-failure
RestartSec=5
User=llmesh
Group=llmesh
# Hardening — the router only needs to write its state directory
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=/var/lib/llmesh

[Install]
WantedBy=multi-user.target
```

Then enable and start it (the `enable` is what makes it start on boot):

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now llmesh-router
sudo systemctl status llmesh-router      # check it came up
journalctl -u llmesh-router -f           # follow logs
```

The **client** and **shim** units are identical except for the `ExecStart` line and description. Neither writes state, so drop the `-state` flag and the `ReadWritePaths` line:

| Role | `Description` | `ExecStart` |
|------|---------------|-------------|
| Router | `llmesh router` | `/usr/local/bin/llmesh-router -config /etc/llmesh/router.yaml -state /var/lib/llmesh/state.db` |
| Client | `llmesh client` | `/usr/local/bin/llmesh-client -config /etc/llmesh/client.yaml` |
| Shim | `llmesh shim` | `/usr/local/bin/llmesh-shim -config /etc/llmesh/shim.yaml` |

The shim reads API keys from the environment. Supply them with an `EnvironmentFile` so they stay out of the unit:

```ini
# in the [Service] section of llmesh-shim.service
EnvironmentFile=/etc/llmesh/shim.env     # e.g. OPENAI_API_KEY=sk-...
```

If `llama-server` also runs as a systemd unit on the same host, add `After=llama-server.service` to the client unit so the client starts after its backend.

### launchd (macOS)

On macOS, run each role as a launchd daemon. Create `/Library/LaunchDaemons/com.llmesh.router.plist`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.llmesh.router</string>
    <key>ProgramArguments</key>
    <array>
        <string>/usr/local/bin/llmesh-router</string>
        <string>-config</string>
        <string>/etc/llmesh/router.yaml</string>
        <string>-state</string>
        <string>/var/lib/llmesh/state.db</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>/var/log/llmesh-router.log</string>
    <key>StandardErrorPath</key>
    <string>/var/log/llmesh-router.log</string>
</dict>
</plist>
```

Load it (loading a daemon in `/Library/LaunchDaemons` makes it start at boot):

```bash
sudo launchctl bootstrap system /Library/LaunchDaemons/com.llmesh.router.plist
sudo launchctl print system/com.llmesh.router      # check status
```

To stop and unload: `sudo launchctl bootout system/com.llmesh.router`.

For the **client** and **shim**, change `Label` (e.g. `com.llmesh.client`), the binary in `ProgramArguments`, and drop the `-state` argument. The shim's API keys go in an `EnvironmentVariables` dict:

```xml
    <key>EnvironmentVariables</key>
    <dict>
        <key>OPENAI_API_KEY</key>
        <string>sk-...</string>
    </dict>
```

---

## Testing

### Unit tests

```bash
go test -v -race -count=1 ./...
```

Run on every pull request, and again before a release publishes. Includes race detection; coverage is uploaded to Codecov. Pull requests also build the router, client and shim images without pushing them, and run `govulncheck`.

### End-to-end tests

```bash
go test -v -timeout 120s ./router/e2e/...
```

Spins up an in-process router with a mock llama.cpp client and exercises the full request path: HTTP → auth → queue → scheduler → WebSocket → response translation. Run on push to `main`.

---

## Releases

Docker images are published to the GitHub Container Registry on every GitHub release:

```
ghcr.io/thomasteoh/llmesh:<version>
```

The package is public, so pulling needs no login or token:

```bash
podman pull ghcr.io/thomasteoh/llmesh:latest    # or: docker pull
```

Publishing needs no personal token either. The `Release` workflow (`.github/workflows/release.yml`) runs when a GitHub release is published. It runs the tests, and if they pass signs in to `ghcr.io` with the workflow's built-in `GITHUB_TOKEN` (`packages: write`), then pushes a multi-arch image (`linux/amd64`, `linux/arm64`). Revoking or clearing a personal access token does not affect either path. If the workflow ever fails to push with a permission error, check that the package's **Manage Actions access** on GitHub still grants this repository write access.

Tags generated per release:

| Tag | Example | Description |
|-----|---------|-------------|
| `{{version}}` | `0.1.0` | Exact release version |
| `{{major}}.{{minor}}` | `0.1` | Major.minor track |
| `latest` | `latest` | Most recent stable release (not applied to release candidates) |

To use the published image instead of building from source, replace the `build:` block in `docker-compose.yml`:

```yaml
services:
  llmesh-router:
    image: ghcr.io/thomasteoh/llmesh:latest
```

---

## API Endpoints

Replace `[HOST]` and `[PORT]` with your router's address (port default: `53002`).

| Endpoint | Description |
|----------|-------------|
| `POST /v1/chat/completions` | OpenAI chat completions (streaming + non-streaming) |
| `POST /v1/messages` | Anthropic messages API |
| `POST /v1/responses` | OpenAI Responses API |
| `GET /v1/models` | List available models (OpenAI-compatible) |
| `GET /v1/models/slots` | llmesh-specific: models the key can currently get a slot on, with available slot counts |
| `GET /health` | Health check, with per-model activity and throughput (no auth) |
| `GET /metrics` | Prometheus metrics, including inference speed percentiles; per model, never per user (no auth) |
| `GET /` | Redirects to the portal |
| `GET /portal` | Portal: sign-in, then the admin dashboard |
| `/portal/...` with a portal token | Manage keys, clients, aliases, rates and budgets, and read usage and logs; see [Portal tokens](#portal-tokens) |
| `POST /portal/api/token-login` | Portal session for an allowlisted machine account (off by default; needs a provider access token) |

All `/v1/*` endpoints require `Authorization: Bearer <api-key>`.

`GET /v1/models/slots` returns only the models the calling key can obtain a slot on **right now**, so it reflects live capacity and per-client owner-slot reservations rather than the full catalogue. Each entry reports `available_slots` (slots the key could acquire immediately), `total_slots` (the key's usable capacity ceiling), `context_window`, and any `aliases` that resolve to the model:

```json
{
  "object": "list",
  "data": [
    { "model": "llama3", "available_slots": 3, "total_slots": 4, "context_window": 8192, "aliases": ["fast"] }
  ]
}
```

`GET /health` needs no auth. Alongside the router-wide `status`, `version`, `clients`, `queue_depth` and `active_jobs` (and `upstreams`, now always an empty list), it reports every model the fleet is serving. Like `/metrics`, it names no client, owner, or API key.

```json
{
  "status": "ok",
  "models": [
    {
      "model": "llama3",
      "state": "decoding",
      "clients": 2,
      "slots": { "total": 8, "busy": 3, "free": 5 },
      "activity": { "prompt_processing": 1, "decoding": 2 },
      "context_window": 32768,
      "modalities": ["text", "vision"],
      "totals": { "requests": 1204, "prompt_tokens": 982441, "completion_tokens": 76210 },
      "recent": {
        "window_seconds": 600,
        "requests": 41,
        "prompt_tokens": 33120,
        "completion_tokens": 2610,
        "prompt_tokens_per_sec": { "p50": 902.22, "p95": 1180.4, "p99": 1204.0 },
        "gen_tokens_per_sec": { "p50": 42.67, "p95": 55.1, "p99": 58.9 },
        "ttft_ms": { "p50": 420.0, "p95": 1800.0, "p99": 2100.0 },
        "queue_ms": { "p50": 0.1, "p95": 12.4, "p99": 30.0 },
        "duration_ms": { "p50": 4200.0, "p95": 9100.0, "p99": 11000.0 }
      }
    }
  ]
}
```

- `state` is `decoding` if any job is generating, else `prompt_processing` if any is still evaluating its prompt, else `idle`, else `offline` while a job briefly outlives the client that was running it.
- `activity` splits in-flight jobs by phase; a job that has produced no output yet is still on the prompt.
- `slots.total` is the combined concurrency of the clients advertising the model. Clients share one pool of slots across every model they serve, so the same capacity is counted for each and `busy` can exceed it.
- `totals` is cumulative since the router started; `recent` covers the rolling `window_seconds` only, the same 10-minute window `/metrics` reports percentiles over.
- The percentile blocks are omitted rather than zeroed when nothing was measured: batch requests never observe `ttft_ms`, and throughput needs a backend that reports timings.

### Errors from the model's backend

Errors come in the shape of the API you called. If output has already been streamed, the 200 has been sent, so the error arrives as an event in the stream.

| Backend's answer | What the caller gets | Retried by the router |
|------------------|----------------------|-----------------------|
| 400, 413, 422 | The same status, with the backend's reason | No |
| 429, 529 | The same status, and its `Retry-After` if it sent one | On another client that can serve it, if there is one. Otherwise no, so the caller can back off |
| 503 | 503, after the retries | Up to 3 attempts |
| Anything else, including 401 and 403 | 502 without details. The key refused was the worker's, not the caller's. | Up to 3 attempts |

A 429 with the code `insufficient_quota` comes from the router itself: a [budget](#budgets) is used up.

Workers from before this was added send no status. Their errors are reported as 502.

---

## Project Structure

```
llmesh/
├── router/                       # Router server
│   ├── config.yaml.example       # Config template
│   ├── Dockerfile
│   └── internal/
│       ├── api/                  # HTTP handlers + auth
│       ├── admin/                # Admin UI
│       ├── hub/                  # WebSocket client registry
│       ├── queue/                # Priority request queue
│       ├── scheduler/            # Dispatch loop
│       └── translate/            # OpenAI/Anthropic/Responses format translation
├── client/                       # Client binary (llama.cpp worker)
│   ├── config.yaml.example       # Config template
│   ├── man/                      # llmesh-client(1) man page
│   ├── Dockerfile
│   └── internal/
│       ├── llamacpp/             # llama.cpp HTTP client
│       ├── localapi/             # Local OpenAI-compatible HTTP endpoint
│       ├── worker/               # Per-job handler
│       └── ws/                   # WebSocket connection + reconnect
├── shim/                         # Shim binary (HTTP API / command-adapter worker)
│   ├── config.yaml.example       # Config template
│   ├── man/                      # llmesh-shim(1) man page
│   └── internal/                 # Backends (http, command) + WebSocket connection
├── pkg/
│   ├── types/                    # Shared message types
│   ├── upstream/                 # Shared HTTP model-server code (used by client + shim)
│   └── wsclient/                 # Shared WebSocket client (used by client + shim)
├── docker-compose.yml            # Router service (build from source)
├── docker-compose.client.yml     # Client service (build from source)
└── docker-compose.shim.yml       # Shim service (build from source)
```

---

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[MIT](LICENSE)
