# Users and access control

pubpkg decides what someone may do from three things: who they are, what they have been given access to, and what the token they are using allows.

## Users

Every token belongs to a user, and a user is identified by an email address. There are two roles:

- **admin**: may do everything, on every package.
- **member**: may do what the settings and grants below allow.

Create the first administrator on the machine where the server's data lives:

```sh
pubpkg user create --email you@example.com --role admin --password-stdin
```

The password is read from standard input so that it stays out of the shell's history. A user created without `--password-stdin` has no password. That suits build servers, which only use tokens, and people who sign in through an identity provider.

```sh
pubpkg user list
pubpkg user update ada@example.com --role admin
pubpkg user update ada@example.com --disable     # stops their tokens and signs them out at once
pubpkg user update ada@example.com --enable
```

People can also get an account by signing in through your identity provider; see [sign-in.md](sign-in.md).

## Who may read

`auth.read` sets who may list and download packages:

| Value | Who may read a package |
| --- | --- |
| `public` | Anyone who can reach the server. |
| `private` (default) | Anyone with a valid token. |
| `restricted` | Administrators, and users with a grant that covers the package. |

## Who may publish

Publishing a new version of an existing package needs `publish` access to that package.

`auth.create_packages` sets who may publish a name that does not exist yet:

| Value | Who may create a package |
| --- | --- |
| `members` (default) | Every user with a `publish` token. |
| `granted` | Only users with a grant of `publish` or higher that covers the name, usually a pattern such as `acme_*`. |

**Whoever publishes a package first is given `admin` access to it.** After that, nobody else can publish it until they are given access. If two people publish the first version of the same new package at the same moment, exactly one becomes its owner and the other is refused.

## Grants

A grant gives a user or a group a level of access to the packages a pattern names.

| Level | Allows |
| --- | --- |
| `read` | Listing and downloading. Matters only when `auth.read` is `restricted`. |
| `publish` | Also publishing new versions. |
| `admin` | Also managing who has access to the package. |

A pattern is a package name, or a name with `*` standing for any run of characters: `acme_*` covers `acme_core`, `acme_ui` and every `acme_` package published later.

```sh
pubpkg grant add --packages acme_core --user bob@example.com --level publish
pubpkg grant add --packages 'acme_*'  --group mobile          --level publish
pubpkg grant list
pubpkg grant list --package acme_core      # what applies to one package
pubpkg grant remove 3
```

When several grants cover a package, the highest level counts.

## Groups

A group is a set of users that can be given access together.

```sh
pubpkg group create mobile
pubpkg group add mobile ada@example.com
pubpkg group remove mobile ada@example.com
pubpkg group list
pubpkg group delete mobile     # also removes the access given to the group
```

Leaving a group ends the access it gave immediately. Group membership can also follow your identity provider; see [sign-in.md](sign-in.md).

## Tokens

A token can do no more than its user may, and can be narrowed further:

| Scope | Allows |
| --- | --- |
| `read` | Installing packages. |
| `publish` | Also publishing. |
| `admin` | Also using the management API. |

`--packages` limits a token to packages matching a name or pattern, for reading as well as publishing. A build pipeline that publishes `acme_ui` needs no more than this:

```sh
pubpkg token create --name ui-pipeline --owner ci@example.com --scope publish --packages acme_ui --expires 90d
```

If `--owner` names nobody yet, a user without a password is created. A token of the `admin` scope cannot be limited to some packages.

`auth.max_token_lifetime` sets the longest a new token may be valid. With it, tokens that never expire cannot be created.

People with a password or an identity-provider account can create and revoke their own tokens on the server's web page instead; see [sign-in.md](sign-in.md).

## What the client shows

| Client output | Cause |
| --- | --- |
| `You are not allowed to publish package …` | The package exists and the user has no `publish` access to it. |
| `Package … does not exist yet and you are not allowed to create it.` | `auth.create_packages` is `granted` and no grant covers the name. |
| `You do not have access to package …` | `auth.read` is `restricted` and no grant covers the package. |
| `This token is limited to packages matching …` | The token was created with `--packages` and this package is outside it. |
| `This token is not allowed to publish packages…` | The token has the `read` scope. |
| `This token is not valid…` | The token was revoked or expired, or its user was disabled. |

## Management API

Everything above can also be done over HTTP, with a token of the `admin` scope:

```sh
curl -H "Authorization: Bearer $TOKEN" https://pub.example.com/api/v1/grants?package=acme_core
curl -H "Authorization: Bearer $TOKEN" -X POST https://pub.example.com/api/v1/grants \
     -d '{"pattern": "acme_*", "group": "mobile", "level": "publish"}'
```

The API is described in OpenAPI form at `/api/v1/openapi.yaml` on your server. It covers tokens, users, groups, grants and the audit log.

What a token may do there depends on its user. An administrator may do everything. A member may manage their own tokens, and may give and take away access to a single package they administer.

## Uploader commands

The endpoints behind the `pub uploader` command of older Dart SDKs, which unpub also offered, are supported:

```
POST   /api/packages/<package>/uploaders          form field "email"
DELETE /api/packages/<package>/uploaders/<email>
```

Adding an uploader gives that user `admin` access to the package; removing one takes their own grant on it away. The caller needs a token of the `admin` scope and `admin` access to the package. The user must already exist.

## Audit log

Every publish, every refused publish, every sign-in and every change to users, groups, tokens and grants is recorded with who did it, when, from which address and under which request ID.

```sh
curl -H "Authorization: Bearer $TOKEN" 'https://pub.example.com/api/v1/audit?action=package.publish&target=acme_core'
```

Changes made with the `pubpkg` command appear as done by `cli`. Behind a reverse proxy the recorded address is the proxy's. Secrets are never recorded. The log is kept in the database and is not trimmed automatically.

## Upgrading from an earlier version

The first start of this version adds the new tables. A user is created for each distinct owner of an existing token, without a password and as a member, and each existing package's `admin` access goes to whoever uploaded its first version. Existing tokens keep working. No user is an administrator afterwards, so make one:

```sh
pubpkg user update you@example.com --role admin
```
