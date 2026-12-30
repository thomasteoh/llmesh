# Upgrading

This page covers the order of an upgrade, what happens while versions differ, how to go back, and how to tell what is running.

## Before you start

1. Read the notes for each release between yours and the new one, at <https://github.com/thomasteoh/llmesh/releases>.
2. Note the version now running, from `/health` or the foot of the portal's menu.
3. [Back up the state database](router.md#back-up-and-restore). Going back depends on it.

## Upgrade the router

With the published image, name the version rather than `latest`, so that a restart never upgrades by surprise:

```yaml
    image: ghcr.io/thomasteoh/llmesh:X.Y.Z
```

```bash
docker compose pull
docker compose up -d
curl -s http://127.0.0.1:53002/health
```

| Tag | Moves |
|---|---|
| `X.Y.Z` | Never |
| `X.Y` | To each patch release of that minor version |
| `latest` | To each release, but not to release candidates |

With a binary, replace the file and restart the service.

A fork's release workflow publishes to the fork's own name, `ghcr.io/<owner>/<repository>`. To run that build, change `image:` to it. The package has to be public, or the host signed in to `ghcr.io`. [Development](../development/index.md) covers publishing.

The router changes its database when it starts: it adds missing tables and columns and removes settings of features that no longer exist. There is no separate command.

Queued and running requests end with an error at the restart, and callers have to send them again. Clients reconnect without help. The first try comes after about a second, and later ones up to a minute apart, so a router that is back within seconds has its fleet within seconds.

## Coming from 0.3.0 or earlier

Release 0.3.1 replaced several features. The router converts what it can the first time a newer version starts on the old database:

| Before | After |
|---|---|
| Accounts with the role admin | Role `owner`. Every other account becomes `member` |
| Send isolation on a user | A policy `isolation-send-<username>`, which denies that user the clients of others |
| Receive isolation on a user | A policy `isolation-receive-<username>`, which denies everyone else that user's clients |
| Slots reserved on a client | **Slots kept for the owner** in the client's [sharing](../guides/sharing.md) settings |
| Upstream routers, where one router joined another as a client | Removed, with their stored tokens |

After the upgrade:

1. Look through the owners, and give those who need less the role `admin` or another [role](../guides/access.md#roles).
2. Look through the policies. They can be edited and deleted like any other.
3. If the router had upstream routers, find the line `upstream routers are no longer supported` in its log. It lists their addresses, and appears only at that first start. Revoke this router's client tokens on each of them, because they still work there. To go on using their models, point a [shim](shim.md#use-another-llmesh-router) at them.

Everybody can still use every model, through the rule `models-default`.

## Upgrade clients and shims

Do them after the router, one machine at a time if other machines serve the same models.

1. Get the new binary from the router's `/downloads/`, or rebuild the container from the new tag.
2. Stop the old process. It finishes the jobs it is running, for up to `shutdown_drain`.
3. Start the new one and check that the **Clients** page shows its version.

Nothing updates a client remotely. The router cannot change the program on another machine.

## Compatibility between versions

The **Clients** page shows the version of each connected client, but the router does not compare it with its own or refuse one. What the two sides can do together is settled by what each announces:

- After a client registers, the router answers with the features it understands. The client uses *draining* and *local load* messages only with a router that listed them. Without the first, a stopping client hands jobs back at once. Without the second, the router does not know that the local API is using slots.
- Fields a side does not know are ignored. An older client that does not report its kind makes `resource.served_by_kind` unknown in [policies](../guides/access.md). An older client that sends no status code with a failure makes the caller see 502 instead of the backend's own status.

An older client therefore keeps working against a newer router, and the other way around, without the newer behaviour. This is what the code does. The project does not promise it for a given number of versions, so keep the time with mixed versions short.

## Go back

The database has no way back to an older format. An older router usually starts on a newer database, because most changes only add columns, but it was never tested against it. Restore instead:

1. Stop the router.
2. Put the backup from before the upgrade in place, as described under [Back up and restore](router.md#back-up-and-restore).
3. Set the old image tag or put the old binary back, and start it.

!!! warning
    Everything changed since the backup is lost, including new keys, usage and revocations. A key revoked after the backup works again until it is revoked again.

Clients and shims store nothing. Put the old binary back and start it.

## Verify what is running

| What | How |
|---|---|
| Router version | `version` in `/health`, or the `listening on` line of its log |
| Client or shim version | `llmesh-client -version`, `llmesh-shim -version` |
| Client or shim in a container | `docker compose -f docker-compose.client.yml exec llmesh-client /client -version` |
| Image contents | The digest, below |

The router binary has no `-version` flag. A binary built without `-X main.version=...` reports `dev`.

Releases carry no signatures, checksums or stand-alone binaries. What can be checked is that a host runs the image the registry has under a tag:

```bash
docker image inspect --format '{{index .RepoDigests 0}}' ghcr.io/thomasteoh/llmesh:X.Y.Z
```

Compare the digest with the one on the package's page on GitHub, or pin it in the compose file, so that the image cannot change under the tag:

```yaml
    image: ghcr.io/thomasteoh/llmesh@sha256:<digest>
```

For a binary you can account for, build it from the release's tag, as shown under [Run it as a binary](router.md#run-it-as-a-binary).
