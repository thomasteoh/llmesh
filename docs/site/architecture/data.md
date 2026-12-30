# Stored data

This page lists what the router keeps, where, for how long, and what it never keeps. It is meant for backups, sizing and privacy questions.

## Where data lives

| Place | Contents | Survives a restart |
|---|---|---|
| State database, one SQLite file | Accounts, credentials as hashes, settings, usage, timings, audit log | Yes |
| Router memory | Waiting and running requests with their prompts, response cache, prompt hashes, recent logs, live metrics | No |
| Router's standard error | Log lines | Depends on what collects it |
| Client or shim | Its configuration file. It writes nothing to disk. | |

The path of the database comes from the `-state` flag. SQLite runs in WAL mode, so two files, `-wal` and `-shm`, belong to it while the router runs. The router creates the file with mode 0600 and removes the permissions of other users from an existing one.

## Never stored

The router does not write prompts, answers, tool calls or images to the database or to its log, and has no setting that would make it.

Two limits to that statement:

- Error messages from a backend, cut to 500 bytes, are logged and passed to the caller. Some servers quote part of the request in an error.
- Text you put into an alias as instructions or an output schema is a setting, and is stored.

Requests are in the router's memory until they are answered. With the [response cache](../guides/optimization.md) on, answers stay in memory for up to its time limit, 10 minutes by default.

## What the database holds

| Data | Kept for |
|---|---|
| Users: name, email address, password hash (bcrypt, cost 12), linked sign-in identities, attributes | Until deleted |
| API keys, client tokens, portal tokens: SHA-256 hash, a short prefix for display, name, owner, limits, last use | Until deleted. An expired key is refused but stays listed. |
| Teams, roles, role bindings, policies | Until deleted |
| Aliases and their behaviour, prices, budgets, settings | Until changed |
| Webhooks, with address and signing secret | Until deleted |
| Webhook deliveries | The last 100 finished; up to 1,000 waiting |
| Sessions, as hashes | 24 hours |
| [Usage](#usage) per hour | 90 days |
| [Performance](#performance) per hour | 90 days |
| [Request log](#request-log) | `request_log.keep_days`, 30 by default, and at most 500,000 rows |
| [Audit log](#audit-log) | 365 days |

Some secrets have to be stored in a usable form: the SMTP password, OAuth and OIDC client secrets, OIDC refresh tokens, and webhook secrets. They are in the database as plain text. Protect the file and its backups accordingly.

### Usage

One row per hour, owner, key label and model, with the number of requests, prompt, completion and cached tokens. Budgets and the usage charts are computed from it. Requests answered from the response cache or shared with an identical running request count no tokens.

### Performance

One row per hour, owner, key label, model and client, with sums and maxima of waiting and running times.

### Request log

One row per attempt, so a request that was retried has several.

| Group | Columns |
|---|---|
| Identity | Time, request ID, attempt number |
| Who and what | Owner, key label, model, requested name, client, streaming or not |
| Result | Outcome, HTTP status from the backend, finish reason, jobs running on the client |
| Timing | Queue wait, time to first token, run time, prompt evaluation, generation |
| Tokens | Prompt, cached, completion |

At the limit of 500,000 rows this table takes about 150 MB. `keep_days: 0` turns the log off, and the [performance page](../guides/performance.md) then has nothing to show.

### Audit log

Who did what to which object, when, and from which address. It covers changes made in the portal, by people and by portal tokens. It does not cover sign-ins or inference requests.

## When data is written

| Data | Interval | Lost if the process is killed |
|---|---|---|
| Accounts, settings, audit | At once | Nothing |
| Usage and performance | Every 30 seconds and on shutdown | Up to 30 seconds |
| Request log | Every 5 seconds and on shutdown | Up to 5 seconds |
| Last use of keys and tokens | At most once a minute | A minute |

Pruning runs at startup and then daily, for the request log hourly.

## Deleting a user

Deleting a user removes the account and its credentials. Usage, request-log and audit rows keep the name, because reports for past periods would change otherwise. If the name is given to a new account later, that account sees only what was recorded since its creation.

## Backups

The database is the only file to back up besides `config.yaml`. Copying the main file alone while the router runs can miss recent writes that are still in the `-wal` file. [Back up and restore](../deploy/router.md#back-up-and-restore) describes a safe copy.

## Database concurrency

Writes go through one connection and wait up to 5 seconds for a lock. Reads for requests and for reports use separate connections, so a long report does not hold up key checks. A network file system is not suitable, because WAL mode needs shared memory between all processes that open the file.
