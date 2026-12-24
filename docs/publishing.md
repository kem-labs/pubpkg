# Publishing packages

## Setup

Point the package at your server in `pubspec.yaml`:

```yaml
publish_to: https://pub.example.com
```

Add a token with the `publish` scope once per machine:

```sh
dart pub token add https://pub.example.com
```

Then publish with `dart pub publish` (or `flutter pub publish`). Add `--force` to skip the confirmation, for example in CI.

The URL must be exactly the one the server is configured with, including any path such as `https://example.com/pub`. The client sends the token only to URLs that start with the one you gave to `dart pub token add`.

## Publishing from CI

Keep the token in a secret and let the client read it from an environment variable:

```sh
dart pub token add https://pub.example.com --env-var PUBPKG_TOKEN
dart pub publish --force
```

The first command stores the variable's name, not the token. Create a separate token for each pipeline so one can be revoked without affecting the others.

## What the server checks

A package is published only if all of these hold. Otherwise nothing is stored and the client prints the reason.

| Check | Rule |
| --- | --- |
| Archive size | At most `publish.max_archive_size` compressed (100 MiB by default). |
| Archive format | A gzip-compressed tar file, at most 50,000 entries and 1 GiB unpacked. |
| Archive contents | Regular files and directories only. No links, device files, absolute paths or paths containing `..`. |
| `pubspec.yaml` | Present at the top level, valid YAML, at most 1 MiB. |
| Package name | Lowercase letters, digits and underscores, starting with a letter or underscore, at most 64 characters, and not a Dart reserved word. |
| Version | A valid Dart version such as `1.2.3`, `2.0.0-beta.1` or `1.0.0+5`. |
| Uniqueness | The version does not exist yet. |

`README.md` and `CHANGELOG.md` at the top level are stored with the version.

## Versions cannot be replaced

Once a version is published its content never changes. Publishing it again fails:

```
Message from server: Version 1.0.0 of package my_package already exists. A published version cannot be replaced; increase the version number and publish again.
```

This is deliberate. Clients record a checksum of each archive in `pubspec.lock`, and a version that changed would break every project that had already installed it. Versions that differ only in formatting, such as `1.0.0` and `01.0.0`, count as the same version.

If two people publish the same version at the same moment, exactly one succeeds.

## Errors and what they mean

| Client output | Cause |
| --- | --- |
| `Authentication is required…` | No token is stored for this URL. Run `dart pub token add` with the exact server URL. |
| `This token is not valid…` | The token was mistyped, revoked or has expired. The client deletes it; add a new one. |
| `This token is not allowed to publish packages…` | The token has the `read` scope. Use one created with `--scope publish`. |
| `You are not allowed to publish package …` | Someone else owns the package. Ask them or an administrator for `publish` access. |
| `This token is limited to packages matching …` | The token was created for other packages. Use another token. |
| `The package archive is larger than the … this server accepts.` | Raise `publish.max_archive_size`, or exclude files with `.pubignore`. |
| `… already exists.` | Increase the version number. |
| `Failed to upload the package.` with nothing else | The request did not reach pubpkg or was cut off, usually by a proxy's own size limit. See [reverse-proxy.md](reverse-proxy.md). |

Each server response carries an `X-Request-Id` header, and the same ID is in the server's log line for the request.

## Who may publish what

Whoever publishes a package first owns it. Anyone else needs to be given `publish` access to the package before they can publish a new version, and the server can be set so that new package names need access too. See [access-control.md](access-control.md).

The server can also check names, dependencies and versions, and ask a service of yours; see [publish-rules.md](publish-rules.md).
