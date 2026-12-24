# Signing in

The server has two small web pages: a sign-in page, and an account page where people create and revoke their own tokens. They use no JavaScript and load nothing from other sites. Open the server's address in a browser to reach them.

After creating a token, the account page shows it once together with the `dart pub token add` command for your server.

People can sign in with a password, through an identity provider, or both.

## Passwords

On by default (`auth.local_login: true`). Accounts are created by an administrator:

```sh
pubpkg user create --email ada@example.com --password-stdin
```

- Passwords must be at least 10 characters. They are stored as salted PBKDF2-HMAC-SHA256 hashes with 600,000 iterations.
- People change their own password on the account page. That signs them out everywhere else.
- After 10 failed attempts for one account within 15 minutes, that account cannot sign in with a password until the 15 minutes have passed. This slows down guessing, and it also means someone who knows an address can keep its owner out for a while; they can still use their tokens. The count is kept in memory, per server process.
- An administrator resets a password with `pubpkg user update EMAIL --password-stdin`.

## An identity provider (OIDC)

Any provider that implements OpenID Connect discovery works, including Keycloak, Okta, Microsoft Entra ID, Google, Authentik, Dex and GitLab.

1. At the provider, register a web application ("confidential client") with this redirect address:

   ```
   <server.public_url>/auth/oidc/callback
   ```

2. Configure pubpkg. Give the client secret as an environment variable to keep it out of the file.

   ```yaml
   server:
     public_url: https://pub.example.com
   auth:
     admin_emails: [you@example.com]
     oidc:
       issuer: https://id.example.com/realms/acme
       client_id: pubpkg
       name: Acme SSO
   ```

   ```sh
   PUBPKG_AUTH_OIDC_CLIENT_SECRET=... pubpkg serve --config pubpkg.yaml
   ```

Set `server.public_url` when you use an identity provider. Without it the redirect address is taken from each request, and the provider will refuse one it does not know.

The server starts and serves packages even when the provider cannot be reached; only signing in through it fails until it is back.

### Who gets an account

Someone who signs in for the first time gets an account as a member. People are matched to accounts **by email address**, so the provider must send the `email` claim. A sign-in is refused when the provider says the address is not verified (`email_verified: false`). Providers that do not send that claim at all are trusted to have checked.

To limit who may sign in:

```yaml
auth:
  oidc:
    allowed_domains: [example.com]      # only these email domains
    allowed_groups: [engineering]       # only members of one of these groups
```

Disabling a user in pubpkg keeps them out even if the provider still lets them in.

### Administrators

- `auth.admin_emails` lists people who are made administrators when they sign in, with a password or through the provider. Use it for the first administrator.
- `auth.oidc.admin_groups` lists provider groups whose members are administrators. When it is set, the provider decides: a user who came from the provider and is no longer in one of the groups stops being an administrator at their next sign-in. Accounts created with `pubpkg user create` keep the role they were given there.

### Groups

Groups are read from the claim named by `auth.oidc.groups_claim` (`groups` by default), which must be a list of names. Some providers send it only when asked: add the scope they require to `auth.oidc.scopes`.

With `auth.oidc.sync_groups: true`, each sign-in makes the user a member of every pubpkg group that is named like one of their provider groups, and removes them from groups they were put in this way and no longer belong to. Groups are not created automatically: create the ones you want to give access to with `pubpkg group create`. Members added by hand stay.

Changes at the provider take effect at the user's next sign-in. Tokens that already exist keep working until then, so disable the user in pubpkg when access must end at once.

### Only the identity provider

```yaml
auth:
  local_login: false
```

Build servers are not affected: their tokens are created with `pubpkg token create` and need no sign-in.

## Sessions

A browser stays signed in for `auth.session_lifetime` (7 days by default). The session cookie is `HttpOnly`, `SameSite=Lax`, limited to the server's path, and marked `Secure` when the public address is HTTPS. Only a hash of it is stored. Every form carries a token that other sites cannot know.
