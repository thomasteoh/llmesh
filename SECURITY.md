# Security Policy

## Reporting a vulnerability

Please report suspected security vulnerabilities privately rather than opening a
public issue. Use GitHub's **[Report a vulnerability](../../security/advisories/new)**
(Security → Advisories) so the report stays confidential until a fix is available.

Include, where possible:

- affected component (router, client, or shim) and version / commit,
- a description of the issue and its impact,
- steps to reproduce or a proof of concept.

We aim to acknowledge reports within a few days and to coordinate a fix and
disclosure timeline with you.

## Supported versions

Security fixes are applied to the latest released `major.minor` track. Older
tracks are not maintained.

## Deployment hardening

llmesh is self-hosted and its security depends on how it is deployed. The
[security page](https://thomasteoh.github.io/llmesh/architecture/security/) of
the documentation explains the design behind these points.

- **Create the first account before others can reach the router.** While no
  account exists, whoever opens the portal can create one, and it owns the
  router.
- **Decide who may reach the open endpoints.** `/health`, `/metrics` and
  `/downloads/` need no credentials. The first two name the models being
  served, with counts and speeds, but no user, key or client.
- **Terminate TLS** in front of the router (reverse proxy) and set
  `server.trust_proxy_headers: true` only when that proxy is trusted. Per-IP rate
  limiting and the session cookie's `Secure` flag then work from the headers it
  sets. Leave it `false` when the router is directly exposed. With more
  than one proxy in a row, also set `server.trusted_proxy_hops`.
- **Treat a client as able to read what it is sent.** The machine that runs a
  request receives its prompt, though not the sender's name. A shared client
  belongs to someone else, and a shim passes prompts to the API it is set up
  for. Sharing settings and policies decide who may use which client.
- **Keep API keys and client tokens secret.** They authenticate callers and
  workers respectively; anyone holding one can use the corresponding capability.
  The router stores only SHA-256 hashes of keys and tokens, so they cannot be
  recovered from a stolen state database. They are shown once, at creation, and
  travel in request headers, so protect them in transit and at the caller.
- **Guard the sign-in secrets in the state database.** OAuth client secrets
  (GitHub, Google, OpenID Connect), OIDC refresh tokens for revalidated
  accounts, and an SMTP password, if you configure those sign-in
  methods, are stored in the state database as plain text, because the router has
  no key to encrypt them under that it would not also store beside them. So
  are webhook addresses and signing secrets. The portal does not show the
  sign-in secrets again and the router does not log them, but anyone who can
  read the database file can read them. Clear a sign-in secret from
  **Settings → Sign-in** when you rotate or retire it, and delete a webhook
  under **Settings → Webhooks**.
- **Serve the portal over TLS before enabling email or OAuth sign-in.** A
  sign-in link is a bearer credential in transit; it lasts 15 minutes, works
  once, and is invalidated by requesting another, but over plain HTTP it is
  readable by anything on the path. The same applies to an OAuth callback,
  which carries an authorization code, and Google will not accept a plain-HTTP
  redirect URI except on localhost.
- **Provider roles take effect at sign-in, or at the next revalidation.**
  With OpenID Connect access control on, removing a user's role at the
  provider stops their next sign-in. Turn on revalidation to have llmesh
  also disable the account, which ends its sessions and stops its keys, within
  the interval; otherwise disable the user here when access must end now.
- **Allow token sign-in only for machine accounts.** With OpenID Connect on,
  subjects listed under *Machine accounts allowed to sign in with a token* can
  get a portal session with an access token. The list is empty by default,
  which refuses everyone. llmesh identifies the token through the provider's
  userinfo endpoint, which does not reveal the token's audience, so a listed
  subject's token from any application at the provider is accepted: do not list
  people, and give machine accounts the smallest role that works.
- **Give portal tokens few permissions and a short life.** A portal token acts
  as the user who made it, within the permissions chosen for it, until it
  expires or is revoked on the user's **Account** page. Signing out or changing
  a password does not stop it; disabling the user does. An account managed by
  an identity provider and removed there loses its tokens only once it is
  disabled here, by revalidation or by you. API keys and clients that a token
  created keep working after it is revoked; the audit log names the token, so
  they can be found.
- **Review accounts made by early token sign-in.** The first release of token
  sign-in had no allowlist and created admins. Any such account is named in the
  router log at startup and on the OpenID Connect settings card. It cannot sign
  in unless allowlisted, but API keys and client tokens it made keep working
  until you disable it.
- **Access rules that match on source address trust the socket peer** unless
  `trust_proxy_headers` is on. Turn it on only behind a proxy that sets
  `X-Forwarded-For` itself; otherwise any caller could claim any address.
  Only the entries your own proxies added (`trusted_proxy_hops`, default 1)
  are believed.
- **Register the redirect URI exactly.** Each provider's callback URL is shown
  on the settings page. Registering a broader pattern than the one shown, where
  a provider permits it, widens where an authorization code can be delivered.
- **Portal sessions are stored hashed** in the state database and survive a
  restart. Changing a password signs out the account's other sessions;
  resetting one or disabling the account signs out all of them.
- **Give API keys an expiry** where you can. An expired key is refused, and
  each key shows when it was last used.
- **Disable a user to cut off their access.** Disabling ends their portal
  session, refuses their API keys and client tokens, and disconnects any
  client already connected with one. Re-enabling restores them unchanged;
  deleting the user (only possible once disabled) destroys them.
- **Restrict the local client API** (`local_api_addr`) to a loopback bind, or
  set `local_api_token`, since anyone who can reach it can run requests otherwise.
  It refuses browser requests, so a web page open on the machine cannot reach
  it through cross-site requests or DNS rebinding.
- **Upgrade clients and shims yourself,** by pulling a new image or replacing
  the program. Neither updates itself.
- **Containers run as non-root** (uid 10001) for the router, client, and shim
  images. For bind-mounted state, chown the host directory
  to 10001 (rootful docker) or map your user with
  `--userns=keep-id:uid=10001,gid=10001` (rootless podman).
