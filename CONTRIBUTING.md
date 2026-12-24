# Contributing to pubpkg

Thanks for your interest. This page covers how to build, test and submit changes.

## Before you start

- For anything larger than a small fix, open an issue first so the approach can be agreed before you write code.
- [docs/PLAN.md](docs/PLAN.md) describes the architecture and the order of work. Changes that fit the current milestone are the easiest to review.
- Report security problems privately. See [SECURITY.md](SECURITY.md).

## Setup

You need Go 1.26 or later. Nothing else is required: the SQLite driver is pure Go, so there is no C toolchain to install.

```sh
git clone https://github.com/kem-labs/pubpkg
cd pubpkg
make test
```

## Checks

Run these before opening a pull request. CI runs the same ones.

```sh
make race    # tests with the race detector
make lint    # gofmt, go vet, staticcheck, govulncheck
make cross   # every release target compiles
make e2e     # the real dart client against the built binary (needs dart on PATH)
```

`make e2e` runs the client with its own home directory and package cache, so it does not touch your tokens or packages. It is skipped when `dart` is not installed, and its nginx and Flutter tests are skipped when those commands are missing. The Melos test downloads Melos from pub.dev and takes about two minutes.

## Code layout

```
cmd/pubpkg/            the command
internal/config/       configuration loading and validation
internal/logging/      logger construction
internal/server/       HTTP routing, middleware, lifecycle
internal/api/pub/      the package repository API
internal/registry/     publishing and reading packages, independent of HTTP
internal/archive/      reading and checking uploaded archives
internal/pubspec/      parsing and checking pubspec.yaml
internal/auth/         access tokens
internal/baseurl/      the server's public address: public_url and forwarding headers
e2e/                   tests that drive the binary with the real dart client
internal/pubsemver/    Dart-compatible version parsing and ordering
internal/store/meta/   metadata store interface; sqlite/ implements it
internal/store/blob/   blob store interface; fs/ implements it
internal/version/      build information
```

## Guidelines

- **Tests come with the change.** A bug fix includes a test that fails without it.
- **Stores are tested through their contract.** `internal/store/meta/metatest` and `internal/store/blob/blobtest` define what every implementation must do. New behaviour of a store interface is added to the contract suite, not only to one implementation's tests. A new implementation must pass the suite unchanged.
- **Version ordering follows Dart.** `internal/pubsemver` must behave exactly like Dart's `pub_semver`. If the two disagree, pubpkg is wrong.
- **Schema changes are new migration files.** Add `internal/store/meta/sqlite/migrations/NNNN_description.sql` with the next number. Never edit a migration that has been released.
- **Keep dependencies few.** Prefer the standard library. Explain any new dependency in the pull request.
- **Errors reach the user as the pub specification defines them**: a JSON body of the form `{"error": {"code": "...", "message": "..."}}` with a fitting status code.
- **Comments explain why**, not what the next line does.

## Commit messages

Use a short imperative subject line, optionally prefixed with the area:

```
server: reject request IDs longer than 64 bytes
```

Explain the reason for the change in the body when it is not obvious.

## License

By contributing you agree that your contributions are licensed under the Apache License 2.0.
