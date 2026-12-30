---
title: Overview
---

# llmesh

llmesh is a self-hosted router for LLM inference. Callers send requests to one HTTP address in the OpenAI or Anthropic format. The router queues each request and sends it to a machine that serves the model and has a free slot. Those machines run a small client that dials out to the router over WebSocket, so they need no public address and no open port.

It is a Go monorepo of three programs, [MIT licensed](https://github.com/thomasteoh/llmesh/blob/main/LICENSE). This site describes the `main` branch, which can be ahead of the latest release.

--8<-- "parts.svg"

## What each part does

| Part | Where it runs | What it does |
|---|---|---|
| Router | One process, reachable by callers and clients | Serves the HTTP API and the portal. Checks keys, access and budgets, converts formats, queues and schedules requests, retries failed ones, records usage. |
| State database | A SQLite file next to the router | Holds users, keys, settings, usage and timings. It never holds prompts or answers. |
| `llmesh-client` | Beside a model server such as llama.cpp or vLLM | Reports the models the server offers, runs jobs against its OpenAI-compatible API, and withdraws a model whose server stops answering. |
| `llmesh-shim` | Anywhere with network access | Joins the router the same way, but runs jobs against a hosted API (OpenAI or Anthropic format) or a shell command. |

The router does not start or load models, and does not install anything on client machines. [Parts and packages](architecture/overview.md) maps each responsibility to its Go package.

## What it does not do

- **No horizontal scaling of the router.** The queue, the running jobs and the client connections live in one process. A second router on the same database would not share them.
- **No splitting of a model across machines.** One request runs on one client from start to finish.
- **No durable queue.** A router restart fails every request that is waiting or running, and callers have to send them again.
- **No stored conversations.** Callers send the whole conversation with every request. The Responses API's `previous_response_id` is refused.
- **No exact token counts.** The router has no tokenizer. It estimates length before a request runs and uses the backend's figures afterwards.
- **No embeddings, image generation, speech or legacy completions endpoints.** [HTTP API](reference/api.md) lists everything there is.
- **No TLS.** The router listens on plain HTTP and expects a reverse proxy in front of it.
- **No client updates from the router.** A router cannot change the program running on a client machine.

## What happens when something fails

A request that fails before any output has reached the caller is tried again, up to three attempts in total, on another client if there is one. Once output has been sent, a failure ends the request with an error. A client that disconnects, a model server that hangs and a hosted API that limits requests are each handled differently. [Failures and recovery](architecture/reliability.md) goes through them one by one.

## Where to go next

| To | Read |
|---|---|
| Decide whether the design fits | [Life of a request](architecture/request-lifecycle.md), [Scheduling](architecture/scheduling.md), [Security model](architecture/security.md) |
| Run it | [Deploy](deploy/index.md), then [First request](guides/first-request.md) |
| Look up a field, status or limit | [HTTP API](reference/api.md), [Errors](reference/errors.md), [Router configuration](reference/router-config.md) |
| Find out why a request failed or was slow | [Errors](reference/errors.md), [Failures and recovery](architecture/reliability.md), [Performance](guides/performance.md) |
| Write a client of your own | [Client protocol](reference/protocol.md) |
| Change the code | [Development](development/index.md) |
