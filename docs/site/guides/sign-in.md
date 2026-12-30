# Sign-in

This page covers the ways to sign in to the portal: a password, GitHub, Google, an OpenID Connect provider or an emailed link. Programs use [keys](keys.md) and are not affected by any of it.

Providers are set up under **Sign-in** in Settings, which takes the permission `settings.manage`. All except passwords need the router's **Public address** to be right, because providers send people back to it. That is under **General**, or `host` in the [configuration](../reference/router-config.md).

## Passwords

Passwords have at least 8 characters and at most 72 bytes. After 15 failed attempts on an account, the router allows one a minute. An address that already has a session for the account is exempt.

A session lasts 24 hours and survives a restart of the router. The **Account** page lists a person's sessions and can end them. Changing a password ends all the others.

**Reset password** in the list of users gives a temporary password, shown once. The portal cannot send it, so pass it on yourself.

The router has no command to recover a lost password. Give two people a role that can manage users, `owner` or `admin`.

## GitHub and Google

1. Register an OAuth app with [GitHub](https://github.com/settings/developers) or a client in the [Google Cloud console](https://console.cloud.google.com/apis/credentials).
2. Enter the callback address that the portal shows. It ends in `/portal/auth/github/callback` or `/portal/auth/google/callback`.
3. Enter the client ID and secret in the portal, switch the provider on, and save.
4. Each person signs in with their password and links their account under **Sign-in methods** on the Account page.

An account at GitHub or Google that nobody has linked cannot sign in. llmesh never creates accounts from these two. It asks GitHub for `read:user` and Google for `openid email`.

## OpenID Connect

This works with providers such as Keycloak, Authentik, Zitadel and Entra ID.

1. Register a web application at the provider with the authorization code flow and the callback address that the portal shows, ending in `/portal/auth/oidc/callback`.
2. Enter the issuer URL, client ID and secret. The issuer must match the one in the provider's discovery document and use HTTPS. HTTP is allowed only on the router's own machine.
3. Choose the token authentication method that the provider expects. PKCE is always used.
4. Save. The router reads the provider's endpoints and says whether it found them.

By default this works like GitHub: people link their existing accounts. The rest is optional.

!!! warning
    Changing the issuer removes all links between accounts and the old provider. Owners need a password that works before you do.

### Take roles from the provider

| Field | Content |
|---|---|
| **Roles claim** | The claim with the person's roles. A dotted name reaches into objects, as in `realm_access.roles` |
| **Role mapping** | One `provider-role=llmesh-role` per line |
| **Groups claim** and **Team mapping** | One `group=team-id` per line |
| **Attribute mapping** | One `claim=attribute` per line, for [policies](access.md#policies) |

With a roles claim set, a person with none of the mapped roles cannot sign in this way.

**Create an account on first sign-in** needs a roles claim. The provider manages the accounts it creates: roles and teams are updated at each sign-in, and those people cannot use another way in. Accounts that were made on the router and linked later keep their own roles.

### Notice people who leave

Without this, a person removed at the provider keeps working keys. **Check these accounts every** makes the router ask the provider about each managed account, at most every 5 minutes. 0 turns it off.

It disables an account when the provider no longer accepts it or it has lost every mapped role. That stops its keys and clients. The next successful sign-in enables it again.

A provider that does not answer disables nobody. If a check would disable more than half of the accounts, and there are at least three, the router disables none of them. It never disables the last admin. The checks use a refresh token, so the provider must allow `offline_access`.

### Machine accounts

A service account at the provider can get a portal session with its access token:

1. Add its subject to **Machine accounts allowed to sign in with a token**.
2. Send the token:

    ```bash
    curl -s -X POST -c cookies.txt \
      https://llmesh.example.com/portal/api/token-login \
      -H "Authorization: Bearer $ACCESS_TOKEN"
    ```

The answer has a session cookie and a `csrf_token`. For scripts that only need the portal API, a [portal token](keys.md) takes less setting up.

!!! warning
    The router accepts any valid access token of a listed subject, including one that the provider issued for another application. List only accounts that exist for this purpose.

## Email links

1. Enter the SMTP relay under **Email link** and save. STARTTLS usually uses port 587, and implicit TLS port 465.
2. Send yourself a message with **Send test**. If it fails, the relay's own answer is shown.
3. Switch on email sign-in.
4. Each person adds their address on the Account page and opens the link sent to it. That link works for 24 hours.

A sign-in link works once, for 15 minutes, and a new one replaces it. The login page gives the same answer whether or not it knows an address.

## Check it

Sign in through the provider in a private browser window, and keep your own session open until that works.

| What happens | Look at |
|---|---|
| The provider refuses the redirect address | The callback address must match the portal's to the letter, `https` included |
| "Not linked" | The person has to link the account first |
| Endpoints not found | The issuer URL, and whether the router can reach the provider |
| It fails after a long wait on the provider's page | The attempt expires after 10 minutes. Start again |
