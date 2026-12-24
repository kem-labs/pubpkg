# What is stable

This page says what you can build on. pubpkg follows semantic versioning from 1.0.0: the things under "Stable" change incompatibly only in a new major version, and a major version is announced with a migration path.

## Stable

- **The pub protocol.** Everything `dart pub` and `flutter pub` use, as the [hosted repository specification](https://github.com/dart-lang/pub/blob/master/doc/repository-spec-v2.md) defines it. This is the Dart team's contract more than ours, and pubpkg follows it.
- **Addresses that end up in other people's files:** archive URLs (`/packages/<package>/versions/<version>.tar.gz`), since they are written into `pubspec.lock`; package pages (`/packages/<package>`); badges; `/documentation/<package>/<version>/`.
- **The management API under `/api/v1`**, as its OpenAPI document describes it. Fields may be added to responses and optional fields to requests; clients must ignore fields they do not know.
- **The configuration file and `PUBPKG_*` variables.** A setting is not removed or given another meaning without a major version. Before that, a renamed setting keeps working under its old name and logs a warning.
- **Tokens.** A token keeps working across upgrades until it expires or is revoked.
- **Webhook payloads and headers**, with the same rule as the API: fields may be added.
- **The backup file format.** A backup made by any 1.x can be restored by any later 1.x.
- **The database.** Any 1.x upgrades the database of any earlier 1.x in place.
- **Command names and flags** of the `pubpkg` binary, and that `pubpkg token create` prints only the token on standard output.

## Not stable

- **The text of messages:** log lines, error messages, the output of commands meant for people. Match on error codes and exit codes, not on wording. The log's field names (`request_id`, `package`, ...) are kept where practical.
- **The web interface's HTML, CSS and templates.** A [custom template](customizing.md) may need changes after an upgrade; the release notes list template changes.
- **Metric names and labels** may be added to; existing ones are renamed only with a note in the release notes and, where possible, a release in which both exist.
- **The database's tables.** They are pubpkg's own. Read through the API, not with SQL.
- **How objects are named in blob storage,** including the cache of pub.dev packages and uploaded documentation.
- **Defaults that concern safety.** A default may become stricter in a minor version when leaving it would keep installations exposed. This is always in the release notes.
- **Anything under `internal/` in the source.** pubpkg is a program, not a Go library.

## Supported clients

pubpkg is tested with the current stable and beta Dart SDKs. Older SDKs that speak version 2 of the protocol (Dart 2.15 and later) are expected to work and are fixed when they do not, as long as the fix does not harm current clients.

## Security fixes

Security fixes are made for the latest minor version. Report vulnerabilities as [SECURITY.md](../SECURITY.md) describes.
