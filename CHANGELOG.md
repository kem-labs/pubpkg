# Changelog

All notable changes to pubpkg are recorded here. Versions follow [semantic versioning](https://semver.org); [docs/stability.md](docs/stability.md) says what that covers.

## 1.0.0

The first release.

### Package repository

- The Hosted Pub Repository Specification v2: listing, downloading with checksums and conditional requests, publishing, security advisories passed on from upstream, and the older endpoints that some tools still use.
- Works with `dart pub`, `flutter pub` and Melos, at the root of a host or under a path, directly or behind a reverse proxy.
- Retracting versions, discontinuing packages, and deleting; a deleted version number is never accepted again.
- A proxy and cache of pub.dev or another upstream, with allow and deny lists, offline mode and `pubpkg mirror`.

### Access

- Users, groups and grants on packages or name patterns at read, publish and admin level.
- Tokens with scopes, package limits and expiry; `pubpkg login` to set up a developer's machine through the browser.
- Sign-in with passwords or any OpenID Connect provider.
- Trusted publishing: CI jobs publish with their platform's identity token.
- Publish rules, a check of new names against pub.dev, a publish webhook, and an audit log.

### Web interface

- Start, search and package pages laid out like pub.dev, with README, changelog, example, installing and versions tabs, light and dark themes, badges, and pages for administering the server.
- API documentation, uploaded with `pubpkg docs upload` or generated on the server, served under `/documentation/`.

### Running it

- One static binary. SQLite and a directory, or PostgreSQL and S3-compatible storage for several processes.
- A management API under `/api/v1` with an OpenAPI description.
- Health endpoints, Prometheus metrics, rate limiting, event webhooks, backup and restore.
- A container image definition, and files for Docker Compose, systemd and Kubernetes (Helm).
