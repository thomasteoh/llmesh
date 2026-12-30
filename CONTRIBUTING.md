# Contributing

How to report a problem, set up a development copy and get a change merged. Report security problems privately, as [SECURITY.md](SECURITY.md) describes, not in an issue.

## Before you start

- For anything beyond a straightforward bug fix, open an issue first to discuss the idea. This avoids wasted effort if the direction doesn't fit the project.
- Check open issues and pull requests before starting work, because someone may already be on it.

## Development setup

```bash
git clone https://github.com/thomasteoh/llmesh
cd llmesh
go build ./...
go test ./...
```

This needs Go 1.26.2 or later. Docker is needed only to build or run the images.

Run the router locally:

```bash
go run ./router/cmd/router -config router/config.yaml.example -state /tmp/llmesh-state.db
```

The portal is then at <http://localhost:53002>. The [quick start](README.md#quick-start) shows how to connect a client and send a request. The [development page](https://thomasteoh.github.io/llmesh/development/) describes the code layout and the release process.

## Running tests

All tests, as CI runs them, with race detection. This includes the end-to-end tests:

```bash
go test -v -race -count=1 ./...
```

The end-to-end tests alone, which run a router and a mock client in one process:

```bash
go test -v -timeout 120s ./router/e2e/...
```

CI runs both on every pull request, along with `gofmt`, `go vet`, `govulncheck` and a build of the three images. The tests must pass before a PR is merged.

## Pull requests

- **Keep PRs focused.** One logical change per PR. If you are fixing a bug and spot an unrelated issue, open a separate PR.
- **Start from `main`.** Branch off the latest `main` and target it on submission.
- **Tests are required.** New behaviour needs tests; bug fixes should include a regression test where practical.
- **Document config changes.** If you add or change a config field, update that program's `config.yaml.example`, its man page if it has one, and its page in the [documentation](https://thomasteoh.github.io/llmesh/).
- **Keep the Help page right.** The portal's Help page (`router/internal/admin/templates/help.html`) describes the version it ships with. Update it with any change that callers or client owners can see.
- **No generated files in the diff.** Do not commit `vendor/` or build artefacts.

### What gets accepted

- Bug fixes with a clear reproduction case
- Performance improvements with a benchmark
- Features that fit the project's scope: routing, scheduling, conversion between API formats, the portal

### What probably won't

- Clients for model servers without an OpenAI-compatible HTTP API (`llmesh-client` targets llama.cpp's; the shim's command backend can wrap anything else)
- Cloud or managed-service integrations
- Breaking changes to the WebSocket protocol without a migration path

## Commit messages

Follow [Conventional Commits](https://www.conventionalcommits.org/). Keep the subject line under 72 characters and in the imperative mood:

```
feat(scheduler): add weighted round-robin option
fix(hub): prevent race on client disconnect
docs: update client config reference
```

Types: `feat`, `fix`, `refactor`, `perf`, `docs`, `test`, `chore`, `build`, `ci`.

Include a body when the *why* is not obvious from the diff.

## Code style

- Standard `gofmt` formatting. Run `go vet ./...` before submitting.
- No external dependencies added without prior discussion.
- Error strings lowercase, no trailing punctuation (Go convention).

## Licence

By contributing you agree that your work is released under the [MIT License](LICENSE).
