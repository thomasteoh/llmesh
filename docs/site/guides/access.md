# Access

This page covers accounts, teams and roles, which models each may use, and policies for anything more specific. By default everyone with an account that has the `member` role or higher may use every model.

Users, roles, model access and policies are sections of the **Settings** page. Teams have their own page.

## Users

**Add user** creates an account with the role `member`. Usernames have up to 64 characters, with no spaces, `/` or `:`. A person can also get an account from an [OpenID Connect provider](sign-in.md#openid-connect).

Disabling an account signs it out, refuses its keys and tokens, and disconnects its clients. Enabling it brings them back. Only a disabled account can be deleted, which deletes its keys and tokens.

Accounts can carry attributes, such as `employment=contractor`, for policies to read. A name has lower-case letters, digits and `_`, up to 32 characters. A value has up to 128.

## Roles

| Role | May |
|---|---|
| `owner` | Do everything. The first account has it |
| `admin` | Do everything except create, change or remove owners |
| `operator` | Manage all clients, the queue, aliases, prices and key limits. Not users, roles, policies or budgets |
| `auditor` | Read everything, including the audit log. Not use models |
| `member` | Use models, and manage their own keys and clients |
| `viewer` | See their own usage. Not use models or create keys |

`team-maintainer` and `team-member` apply inside a team.

Custom roles are built from a list of permissions. Nobody can create or give out a role with permissions they do not hold. The last owner cannot be removed, nor the last admin account disabled or deleted.

## Teams

A team owns keys, clients, usage and a budget of its own, so they outlive a member's account. Admins and owners create teams, and the creator becomes the maintainer. Maintainers manage the members, keys and clients. Other members can use the team's private clients.

Members' own keys still belong to them. Requests act for the team only with a key whose owner is `team:<id>`.

Disabling a team stops its keys and disconnects its clients. Deleting it deletes its keys and client tokens.

## Model access

A rule under **Model access** allows or denies models, by name or with `*`, to users, teams and roles. An empty field covers everyone. If more than one is filled in, the rule covers people who match all of them.

- One matching deny rule is enough to refuse.
- A model that no rule allows is refused.
- The rule `models-default`, "Everyone may use every model", exists from the start.

To let people use only some models, add rules that allow those, then disable or delete `models-default`. Until that rule is gone, the others change nothing.

!!! warning
    A new router lets every member use every model, including hosted ones that cost money. Limit those before you hand out accounts.

A refused model is missing from the person's `/v1/models`, and a request for it gets a 403 that names the rule. Rules cover the models behind an [alias](aliases.md), not the alias's name.

## Policies

Rules are stored as policies, and the **Policies** section edits all of them as JSON. A policy can also test attributes, the time, the caller's address, what kind of machine serves a model, and more. It can cover any permission, not only model use.

This one stops contractors from using models served by a shim at any time, and all models outside office hours:

```json
{
  "id": "contractors-office-hours",
  "name": "Contractors: no shim models, office hours only",
  "effect": "deny",
  "enabled": true,
  "subject": {"attrs": {"employment": "contractor"}},
  "actions": ["model.use"],
  "resource": {"type": "model"},
  "condition": {"any": [
    {"ne": ["resource.served_by_kind", "llama.cpp"]},
    {"not": {"time_between": ["context.time", "08:00", "18:00", "Australia/Melbourne"]}}
  ]}
}
```

The simulator gives these answers for it, with `employment=contractor` set on `alice`:

| Who | Model | Time | Answer |
|---|---|---|---|
| `alice` | On a client | 10:00 | Allowed |
| `alice` | On a client | 20:00 | Denied |
| `alice` | On a shim | 10:00 | Denied |
| `admin` | On a client | 20:00 | Allowed |

### How conditions work

| Part | Values |
|---|---|
| Operators | `eq`, `ne`, `in`, `not_in`, `has`, `glob`, `cidr`, `lt`, `le`, `gt`, `ge`, `exists`, `time_between` |
| Combined with | `all`, `any`, `not` |
| Who asks | `subject.id`, `subject.roles`, `subject.teams`, `subject.attrs.<name>` |
| The resource | `resource.id`, `resource.owner`, `resource.team` |
| A model | `resource.context_size`, `resource.modalities`, `resource.pricing_basis`, `resource.served_by_kind` |
| The request | `context.time`, `context.source_ip`, `context.endpoint`, `context.priority`, `context.credential_kind` |

`time_between` can run past midnight, and does not include its end. A machine reports its own `served_by_kind`, so a policy on it trusts whoever runs the machine. `context.source_ip` is right only when the [trusted proxies](../deploy/router.md#reverse-proxy-and-tls) are.

If a condition tests something the request does not have, an allow policy does not apply and a deny policy does.

The router checks a policy before saving it and refuses unknown fields. It also refuses one that would lock out everyone who can fix it. Only an owner can save a deny that covers the management of policies, users, roles or owners.

## Try it before saving

The **Simulator** answers whether somebody may do something, and which policy decides.

1. Put the new policy under **Draft policy**.
2. Fill in who, the action (`model.use` for models) and the resource, and select **Check**. The answer shows the result now and with the draft. Times are in the router's time zone.
3. Select **Replay the last 24 hours with the draft**. It lists which of the last day's use would have been denied or allowed instead.
4. Save the policy.

The replay knows only who used which model. It has no address, endpoint or machine kind, so denies that test those count as if they applied.

## Find out why something was refused

**Recent denials** lists the last 200 refused requests with the policy behind each. It starts empty when the router restarts. The router's log keeps them for as long as you keep logs.

[Security model](../architecture/security.md) describes how decisions are made.
