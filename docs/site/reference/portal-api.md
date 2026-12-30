# Portal API

This page describes how scripts read figures and manage keys, clients and aliases through the portal's HTTP routes, using a portal token.

## Tokens

Create a token on your account page, `/portal/account`. It has:

- A name of up to 48 letters, digits, spaces, dots, hyphens and underscores.
- An expiry date, 1 to 365 days ahead.
- One or more permissions, chosen from those you hold yourself.

The token starts with `pt-` and is shown once. It acts as you, limited to its permissions. Each request is checked against both the token's permissions and your own at that moment, so a token loses a right when you do. It stops working when it expires, when it is revoked, or when your account is disabled.

A token works only on the routes on this page. It cannot manage users, roles, policies, sign-in, passwords or tokens, or start a portal session.

## Requests

```bash
curl -H "Authorization: Bearer pt-yourname-..." \
  "https://llmesh.example.com/portal/api/usage?range=7d&group=model"

curl -H "Authorization: Bearer pt-yourname-..." \
  -d label=ci -d expires_days=30 \
  https://llmesh.example.com/portal/api-keys
```

GET routes read the query string. POST routes read form fields (`application/x-www-form-urlencoded`), not JSON.

Do not send a session cookie along. If there is one, the token is ignored and the request is treated as coming from a browser, which needs a CSRF token.

## Answers

| Case | Status | Body |
|---|---|---|
| A change was made | 200 | `{"ok": true}`, some with a `message` |
| A key was created | 200 | `{"ok": true, "key": "sk-…", "key_hash": "…"}` |
| A client was created | 200 | `{"ok": true, "token": "ct-…", "token_hash": "…"}` |
| A field is wrong | 400 | `{"error": "…"}` |
| The token is not valid | 401 | `{"error": "…"}` |
| A permission is missing, or the route takes no tokens | 403 | `{"error": "…"}` |
| Wrong method | 405 | `{"error": "…"}` |
| Too many requests from one address | 429 | `{"error": "…"}` |

Most POST routes accept 20 or 30 requests a minute from one address. Changes appear in the audit log as `alice (token ci)`.

Other routes name keys and clients by `key_hash` and `token_hash`, which the lists and the create routes return. The hash is not a secret and cannot be used to sign in.

## Figures

| Route | Permission | Parameters |
|---|---|---|
| `GET /portal/api/usage` | `usage.view` | `range`, `group`, `step`, `tz` |
| `GET /portal/api/perf` | `usage.view` | `range`, `group`, `metric`, `step`, `tz` |
| `GET /portal/api/performance` | `usage.view` | `range`, `model`, `client`, `split`, `step`, `tz` |
| `GET /portal/api/requests` | `usage.view` | `range`, `from`, `to`, `model`, `client`, `outcome`, `sort`, `limit`, `format` |

How much a token sees depends on the scope of the permission: your own requests, your teams' or everyone's. Client names appear only with `fleet.view`.

### Periods and steps

`range` is the period up to now. `step` is the time each point covers.

| Route | `range` | Default | `step` for each range |
|---|---|---|---|
| `usage`, `perf` | `24h`, `7d`, `30d`, `90d` | `7d` | `24h`: `1h`, `3h`, `6h`. `7d`: `1h`, `6h`, `1d`. `30d`: `1d`, `7d`. `90d`: `1d`, `7d`. |
| `performance` | `1h`, `6h`, `24h`, `7d`, `30d` | `24h` | `1h`: `1m`, `5m`, `15m`. `6h`: `5m`, `15m`, `30m`, `1h`. `24h`: `15m`, `1h`, `3h`, `6h`. `7d`: `1h`, `3h`, `6h`, `1d`. `30d`: `6h`, `1d`, `7d`. |

With `step=auto` the router chooses:

- For `usage` and `perf`, always `1h`, `6h`, `1d` and `7d` for the four ranges in order.
- For `performance`, the shortest step at which at least a third of the points have requests and those have three on average per line. If none qualifies, the longest.

Without `step`, `performance` does the same as with `auto`. `usage` and `perf` then return one point per hour for `24h` and `7d`, and one per UTC day for `30d` and `90d`.

`tz` is your offset from UTC in minutes, from -840 to 840, for example `600` for UTC+10. Points then begin on whole steps of your clock, days at your midnight and weeks on a Monday. The offset is the same for the whole period, so days on the other side of a change to daylight saving time begin an hour out. It has no effect on `usage` and `perf` without a `step`. `usage` and `perf` read figures stored by the UTC hour. With an offset that is not a whole number of hours, each stored hour counts in the point in which it began.

The first point can begin before the period does, because points are whole steps.

### Usage

`group` is `model` (default), `user` or `key`. The answer has `buckets`, the time at which each point begins, and up to eight `series` plus one named `other`:

| Field of a series | Meaning |
|---|---|
| `name` | Model, user or key label |
| `requests`, `prompt_tokens`, `completion_tokens` | One value for each bucket |
| `cost_micro` | Cost for each bucket, in millionths of the currency |
| `total_requests`, `total_tokens` | Sums over the period |
| `actual_cost_micro`, `estimated_cost_micro` | Sums, split by how the price is marked |

`step` and `step_ms` are present if a step was asked for.

### Speed by the hour

`/portal/api/perf` reads the hourly sums, which are kept for 90 days. `metric` is `gen_tps`, `prompt_tps`, `ttft`, `queue` or `total`. `group` is as above, or `client`. Values are averages. A point without a measurement is `null`.

### Performance

`/portal/api/performance` reads the [request log](../architecture/data.md#request-log). `split` divides the lines by `model` or `client`. Each measure has a `median` and a `tail`: the value that 95% of requests did better than. The measures cover generation speed, prompt speed, `ttft`, `queue` and `run`.

| Field | Meaning |
|---|---|
| `since`, `step`, `step_ms`, `points` | Start of the first point in Unix milliseconds, the step in use, its length, and the number of points |
| `steps` | Steps that this range offers |
| `lines` | For each line `attempts`, `failed`, `stopped` and `measures`, one value for each point |
| `dropped` | Number of lines left out of the answer |
| `total`, `by_model`, `by_client`, `by_size`, `by_load` | The same measures over the whole period |
| `log_start` | Start of the log, if it is later than the period's |
| `keeps_log` | False if `request_log.keep_days` is 0 |

### Requests

| Parameter | Values |
|---|---|
| `range` | As for `performance` |
| `from`, `to` | Unix milliseconds, to narrow the range |
| `model`, `client` | Exact names |
| `outcome` | `failed` |
| `sort` | `recent` (default), `ttft`, `queue`, `run`, `generation`; the slowest come first |
| `limit` | 50 by default, at most 500 |
| `format` | `csv` for a file of up to 100,000 rows |

Each row is one attempt: `at`, `request_id`, `attempt`, `model`, `requested_as`, `client`, `user`, `key`, `stream`, `outcome`, `status`, `finish_reason`, `running`, `queue_ms`, `ttft_ms`, `run_ms`, `prompt_tok_per_sec`, `gen_tok_per_sec`, `prompt_tokens`, `cached_tokens`, `completion_tokens` and `timed_by`, which is `backend` or `router`.

`outcome` is `ok`, `error`, `limited` (the backend limited the request), `lost` (the client went away), `timeout` or `stopped` (cancelled).

## Current state

| Route | Permission | Parameters | Returns |
|---|---|---|---|
| `GET /portal/api/jobs` | `job.view` or `client.manage` | | Running requests |
| `GET /portal/api/connections` | `client.view` | | Connected clients |
| `GET /portal/api/logs` | `settings.view` | `category`, `limit` (200, at most 500) | Recent router logs |
| `GET /portal/api/audit` | `audit.view` | `limit` (200, at most 1,000) | The audit log |

## API keys

| Route | Permission | Fields |
|---|---|---|
| `GET /portal/api-keys` | `key.view` | |
| `POST /portal/api-keys` | `key.create` | `label`, `for_user`, `expires_days` (0 for never, at most 3650), `priority`, `scope_models` (comma-separated), `scope_endpoints` |
| `POST /portal/api-keys/revoke` | `key.manage` | `key_hash` |
| `POST /portal/api-keys/budget` | `key.manage` | `key_hash`, `day_tokens`, `month_tokens`, `day_cost`, `month_cost` |
| `POST /portal/api-keys/priority` | `key.limits` | `key_hash`, `priority` |
| `POST /portal/api-keys/max-concurrent` | `key.limits` | `key_hash`, `max_concurrent` |

`priority` is `high`, `normal` or `low`. `scope_endpoints` takes `chat`, `messages` and `responses`. A budget field that is left out means no limit.

The list has `key_hash`, `prefix`, `owner`, `label`, `priority`, `max_concurrent`, `scope_models`, `scope_endpoints`, `created_at`, `expires_at` and `last_used_at` for each key.

## Clients

| Route | Permission | Fields |
|---|---|---|
| `GET /portal/clients` | `client.view` | |
| `POST /portal/clients` | `client.create` | `name`, `for_user` |
| `POST /portal/clients/revoke` | `client.manage` | `token_hash` |
| `POST /portal/clients/owner-slots` | `client.share` | `token_hash`, `model` (a name or `any`), `slots` |
| `POST /portal/clients/sharing` | `client.share` | `token_hash`, `mode` (`private`, `idle`, `shared`), `with`, `per_requester_max`, `reserved_default` |

The list has `token_hash`, `prefix`, `owner`, `name`, `status`, `sharing`, `models`, `created_at` and `last_used_at` for each client.

## Queue and running requests

| Route | Permission | Fields |
|---|---|---|
| `POST /portal/jobs/cancel` | `job.cancel` or `client.manage` | `request_id` |
| `POST /portal/queue/cancel` | `queue.cancel` | `request_id` |

Both answer `ok` even if the request has already ended.

## Aliases

| Route | Permission | Fields |
|---|---|---|
| `POST /portal/model-aliases` | `alias.manage` | `alias`, `model`, `tier` |
| `POST /portal/model-aliases/reorder` | `alias.manage` | `alias`, `model`, `dir` (`up` or `down`) |
| `POST /portal/model-aliases/behaviour` | `alias.manage` | See below |
| `POST /portal/model-aliases/delete` | `alias.manage` | `alias`, `model` (left out: the whole alias) |

`behaviour` replaces everything the alias does, and a field left out is cleared. Its fields are `alias`, `instructions`, `temperature`, `top_p`, `max_tokens` and `reasoning_effort`, each of these four also with `_fixed`, further `defaults` and `fixed` settings, `format` (`labels` or `schema`), `labels` (one per line), `schema`, `check` and `retries`. [Aliases](../guides/aliases.md) explains them.

The aliases themselves are listed in the portal at `/portal/aliases`, which tokens cannot read. `GET /v1/models` lists their names.

## Prices and budgets

| Route | Permission | Fields |
|---|---|---|
| `POST /portal/settings/pricing` | `pricing.manage` | `model`, `input_rate`, `output_rate`, `cached_rate`, `basis` (`actual` or `estimated`); rates are per million tokens |
| `POST /portal/settings/pricing/delete` | `pricing.manage` | `model` |
| `POST /portal/budgets/owner` | `budget.manage` | `owner` (a user, or `team:` and the team), `day_tokens`, `month_tokens`, `day_cost`, `month_cost` |

[Costs and budgets](../guides/costs-and-budgets.md) explains how they are applied.
