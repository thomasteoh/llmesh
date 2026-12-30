# Development

This page describes how the repository is laid out, built, tested and released.

## Layout

| Path | Contents |
|---|---|
| `router/cmd/router` | The router's entry point, `/metrics` |
| `router/internal/api` | HTTP API handlers, admission, streaming |
| `router/internal/translate` | Conversion between API formats |
| `router/internal/queue`, `scheduler` | The queue, and the choice of request and client |
| `router/internal/hub` | Client connections, running jobs, leases, retries |
| `router/internal/admin` | Portal, database, usage, webhooks |
| `router/internal/authz` | Roles, policies, sharing |
| `router/internal/behaviour`, `reqopt`, `respcache`, `dedup` | Alias behaviour, prompt optimisation, response cache, joining identical requests |
| `router/e2e` | End-to-end tests and the model simulator |
| `client`, `shim` | The two client programs |
| `pkg/types` | Protocol messages and shared types |
| `pkg/wsclient` | The client side of the protocol, used by client and shim |
| `pkg/upstream` | Requests to model servers: addresses, errors, retry rules |
| `docs/site` | This site |

[Parts and packages](../architecture/overview.md) describes how the packages work together.

## Build and run

Go 1.26 or later is enough. SQLite is compiled in and needs no C compiler.

```bash
go build ./...
go run ./router/cmd/router -config router/config.yaml.example -state /tmp/llmesh.db
```

The portal is then at `http://localhost:53002/portal/`, and asks for a first account.

The router image also contains client and shim binaries for Linux and macOS, which it serves at `/downloads/`. `./build-router.sh --no-clients` leaves them out. The version shown by the programs is set at build time with `-ldflags "-X main.version=…"`.

## Tests

```bash
go test -race -count=1 ./...
go test -timeout 120s ./router/e2e/...
```

The end-to-end tests start a real router with simulated clients in one process. They need no model and no network. The race detector (`-race`) needs a C compiler; the rest does not.

### The model simulator

`TestModel` in `router/e2e/model_test.go` checks the handler, queue, scheduler and hub together against rules that must always hold. It connects clients, sends requests, breaks connections, drains and slows clients in a random order given by a seed. It runs on a virtual clock and in-memory connections, so timeouts take no real time and a seed always gives the same events.

After every few events it checks, among other things, that:

- Each request is in exactly one place: queued, running or finished.
- No caller waits for a request that nobody has, and no request runs that nobody waits for.
- Limits hold: slots, limits per model, reserved slots, sharing, per requester.
- A draining client gets no jobs.
- No request waits that a free client could run.
- Every answer is exactly what one client said, not a mixture of two attempts.

| Flag | Default | Meaning |
|---|---|---|
| `-model.seed` | 1 | First seed |
| `-model.seeds` | 60 | Number of seeds |
| `-model.steps` | 120 | Events per seed |

A failure names its seed. To repeat it:

```bash
go test ./router/e2e -run TestModel -model.seed=17 -model.seeds=1 -v
```

Changes to the queue, scheduler or hub deserve a longer run, for example `-model.seeds=2000`.

## Continuous integration

| Workflow | Runs |
|---|---|
| `test.yml` | `gofmt`, `go vet`, all tests with the race detector |
| `e2e.yml` | End-to-end tests |
| `images.yml` | Builds the three images and starts them |
| `vuln.yml` | `govulncheck`, also once a week |
| `docs.yml` | Builds this site, and publishes it from `main` |
| `release.yml` | On a published GitHub release |

## Releases

Publishing a GitHub release runs the tests, then builds the router image for amd64 and arm64 and pushes it to `ghcr.io/thomasteoh/llmesh`. It gets the tags of the version, of its major and minor version, and `latest` unless the tag contains `-rc`.

The workflow signs in to the registry with the `GITHUB_TOKEN` that GitHub gives each run, which it grants `packages: write`. No personal access token or stored secret is involved. If a push fails for lack of permission, open the package's settings on GitHub and check under Manage Actions access that this repository has the role Write.

There are no published images for client and shim. Their binaries come from a router's `/downloads/`, and their images are built from source with the Compose files.

## Contributing

[CONTRIBUTING.md](https://github.com/thomasteoh/llmesh/blob/main/CONTRIBUTING.md) has the rules for pull requests. Commit messages follow Conventional Commits. A change to a configuration field also changes the `config.yaml.example` next to it and the reference page here.

Report security problems as described in [SECURITY.md](https://github.com/thomasteoh/llmesh/blob/main/SECURITY.md), not in a public issue.

## This site

The sources are Markdown files in `docs/site`, built by MkDocs with the Material theme. Diagrams are SVG files in `docs/diagrams`, inserted into the page so that their colours follow the theme.

```bash
python3 -m venv /tmp/docs-venv
/tmp/docs-venv/bin/pip install -r docs/requirements.txt
/tmp/docs-venv/bin/mkdocs serve
```

The build fails on a broken link or anchor. A page that a browser opens must not load anything from another host, which rules out web fonts, badges and embedded scripts from a CDN.
