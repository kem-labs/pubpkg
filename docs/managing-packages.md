# Retracting, discontinuing and deleting

Three ways to take something back, from mild to final. Prefer the mildest that does the job.

| | What it does | Builds that use it | Who may | Undo |
| --- | --- | --- | --- | --- |
| **Retract** a version | `dart pub get` stops choosing it and warns those who have it | keep working | a package administrator | yes |
| **Discontinue** a package | marks it unmaintained, optionally naming a replacement | keep working, with a notice | a package administrator | yes |
| **Delete** a version or package | removes it and its archive | **break** | a server administrator | **no** |

Each can be done on the package's Admin tab, with the command line on the server, or through the management API. All are recorded in the audit log and reported to [webhooks](webhooks.md).

## Retract

For a version that should not have been published: a broken build, a wrong version number.

```sh
pubpkg package retract acme_ui 2.0.0
pubpkg package retract --undo acme_ui 2.0.0
```

A project resolving its dependencies afresh gets another version. A project whose `pubspec.lock` already names the retracted version keeps it, and `dart pub get` says that it is retracted. The client remembers a package's versions for a while, so a machine that looked recently may show the warning later.

pub.dev allows retracting only within seven days of publishing; pubpkg has no such limit.

## Discontinue

```sh
pubpkg package discontinue --replaced-by acme_design acme_ui
pubpkg package discontinue --undo acme_ui
```

`dart pub get` tells its users that the package is discontinued and what replaces it. The package's page shows the same.

## Delete

For what must not stay available: a secret in an archive, something published to the wrong server.

```sh
pubpkg package delete --yes acme_ui 2.0.0   # one version
pubpkg package delete --yes acme_ui         # the whole package
```

- Every build that depends on a deleted version fails until its dependencies are changed. Machines that already downloaded it keep their copy in their own cache: **deleting does not take a leaked secret back. Revoke the secret.**
- **A deleted version number is never used again.** Publishing it again is refused, because machines that still hold the old archive would silently disagree with those that download the new one. Publish the fix under a higher number.
- Deleting the last version of a package deletes the package.
- Deleting a package frees its name, removes the access given to that package by name, and forgets its deleted version numbers. Access given by pattern (`acme_*`) stays.
- Only server administrators may delete, on purpose: it breaks other people's builds.

## The API

```
PUT    /api/v1/packages/{name}/versions/{version}/retraction
DELETE /api/v1/packages/{name}/versions/{version}/retraction
PUT    /api/v1/packages/{name}/discontinuation      {"replaced_by": "other"}
DELETE /api/v1/packages/{name}/discontinuation
DELETE /api/v1/packages/{name}/versions/{version}
DELETE /api/v1/packages/{name}
```

They need a token with the `admin` scope. The full description is served at `/api/v1/openapi.yaml`.
