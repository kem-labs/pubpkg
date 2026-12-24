# pubpkg

A self-hosted package repository for Dart and Flutter, written in Go.

pubpkg lets a team host private packages on its own infrastructure and use them with the standard `dart pub` and `flutter pub` tools. It is an alternative to [unpub](https://github.com/pd4d10/unpub), which is no longer maintained.

> **Status: 1.0.0.** The pub protocol, the management API, the configuration and the data formats are stable from here: see [what is stable](docs/stability.md). pubpkg is tested with the real `dart`, `flutter` and Melos clients, behind nginx, and on SQLite, PostgreSQL 17 and S3-compatible storage. [CHANGELOG.md](CHANGELOG.md) lists what a release contains.

## Why

- **One static binary, no required services.** It runs with an embedded SQLite database and a local directory. No MongoDB, no Dart SDK on the server.
- **Follows the [Hosted Pub Repository Specification v2](https://github.com/dart-lang/pub/blob/master/doc/repository-spec-v2.md)**, including token authentication as the `dart pub token` command expects it.
- **Private by default**, with per-package permissions and sign-in through any OIDC provider.
- **One address for private and public packages**, with a cache of pub.dev that keeps builds working when it is away.
- **Works offline and air-gapped**: nothing is loaded from Google or a CDN, and the server can run without any connection to pub.dev.

These are the project's goals. What exists today is listed next.

## What works today

- **Publishing and installing** with unmodified `dart pub` and `flutter pub`, following the repository specification: package listings with `archive_sha256`, downloads, the upload flow, conditional requests, and the older endpoints some tools still use.
- **Token authentication.** Tokens belong to a user, have a `read`, `publish` or `admin` scope, an optional expiry and an optional limit to some packages, and are stored only as hashes.
- **Per-package permissions.** Whoever first publishes a package owns it. Access is given to users or groups at `read`, `publish` or `admin` level, for one package or for a name pattern such as `acme_*`. Reading can be public, need a token, or be restricted per package.
- **Sign-in.** People sign in with a password or through any OpenID Connect provider and create their own tokens on a small web page. Groups and administrators can follow the provider.
- **Web interface.** A start page, search and package pages laid out like pub.dev: README, changelog, example, install instructions and versions for each package, filters by platform and SDK, download counts, light and dark themes, and pages for administering users, groups and access. Served entirely by the binary, with nothing loaded from other sites.
- **Branding.** A name, logo and colours in the configuration; replaceable stylesheet and page templates.
- **Publish rules.** Required name pattern, allowed uploader domains, no `git` or `path` dependencies, allowed dependency hosts, no pre-releases for chosen packages, a check that a new name does not exist on pub.dev, and a webhook for everything else.
- **Management API and audit log.** Tokens, users, groups and grants over HTTP with an OpenAPI description, and a record of every publish, refusal, sign-in and change.
- **Clear errors in the client.** A missing or wrong token, a duplicate version, an oversized or malformed archive and an invalid `pubspec.yaml` each produce a message that says what to do.
- **Safe publishing.** A version can never be replaced, concurrent publishes of one version let exactly one win, and uploads are streamed to disk with size limits instead of being held in memory.
- **Reverse proxies and subpaths.** Set `server.public_url`, or list `server.trusted_proxies` to use forwarding headers.
- **pub.dev proxy and cache.** Packages not hosted here are fetched from pub.dev (or another upstream), verified against their checksum, kept and served, so `PUB_HOSTED_URL` can point at pubpkg for everything. Cached packages keep working when upstream is away; `pubpkg mirror` fills a server for networks without access, from a `pubspec.lock` or by name; allow and deny lists decide which names may come from upstream.
- **Trusted publishing.** CI jobs on GitHub Actions, GitLab CI or any OpenID Connect issuer publish with their short-lived identity token, matched against rules on repository and ref, so no token is stored in CI.
- **API documentation.** The output of `dart doc` is uploaded per version, or generated on the server if you turn that on, served under `/documentation/` and linked from the package page, confined by a content security policy.
- **`pubpkg login`.** Sets up a developer's machine: it shows a code, the developer approves it in the browser, and the Dart client has its token. Nobody copies a token by hand.
- **Retract, discontinue, delete.** A version can be retracted and a package marked discontinued by its administrators, as on pub.dev; server administrators can delete, after which a version number is never reused.
- **Storage choices.** SQLite and a local directory by default; PostgreSQL and S3-compatible storage (with optional signed download URLs) for running several processes.
- **Webhooks.** Signed, retried notifications when a package is published, retracted, discontinued or deleted.
- **Operations.** `/healthz` and `/readyz`, Prometheus metrics on a separate port, a per-client rate limit, structured logs with request IDs, graceful shutdown, `pubpkg backup` and `pubpkg restore`, and deployment files for Docker Compose, systemd and Kubernetes (Helm).

Not built: package scores, and attestations (Sigstore provenance) on publish, which the specification makes optional.

## Quick start

Requires Go 1.26 or later to build. The server needs nothing else at run time.

```sh
make build
./pubpkg serve
```

In another terminal, create yourself an account, then a token, and give the token to the Dart client:

```sh
./pubpkg user create --email you@example.com --role admin --password-stdin
./pubpkg token create --name laptop --owner you@example.com --scope publish
dart pub token add http://localhost:4000
```

The first command reads a password from standard input. With it you can also sign in at http://localhost:4000 and create tokens there.

Publish a package whose `pubspec.yaml` has `publish_to: http://localhost:4000`:

```sh
dart pub publish
```

And depend on it from another project:

```yaml
dependencies:
  my_package:
    hosted: http://localhost:4000
    version: ^1.0.0
```

State is kept in `./data` by default.

## Documentation

- [Quick start](docs/quick-start.md)
- [Publishing packages](docs/publishing.md)
- [Using packages](docs/using-packages.md)
- [Public packages: the pub.dev proxy, cache and offline use](docs/upstream.md)
- [Users and access control](docs/access-control.md)
- [Signing in: passwords and identity providers](docs/sign-in.md)
- [Publish rules, the pub.dev name check and the webhook](docs/publish-rules.md)
- [The web interface: pages, search, badges](docs/web-interface.md)
- [Customizing the web interface](docs/customizing.md)
- [Publishing from CI without a stored token](docs/trusted-publishing.md)
- [API documentation](docs/api-docs.md)
- [Retracting, discontinuing and deleting](docs/managing-packages.md)
- [Deploying: Docker Compose, systemd, Kubernetes](docs/deployment.md)
- [Database and storage: SQLite, PostgreSQL, S3](docs/storage.md)
- [Operating: health, metrics, rate limits, backup](docs/operations.md)
- [Webhooks](docs/webhooks.md)
- [Upgrading](docs/upgrading.md)
- [What is stable](docs/stability.md)
- [Changelog](CHANGELOG.md)
- [Running behind a reverse proxy](docs/reverse-proxy.md)
- [pubpkg and the alternatives](docs/comparison.md)
- [Plan and roadmap](docs/PLAN.md)

## Configuration

Settings are read from, in increasing order of precedence:

1. Built-in defaults.
2. A YAML file, given with `--config` or `PUBPKG_CONFIG`.
3. Environment variables.
4. Command-line flags.

[`pubpkg.example.yaml`](pubpkg.example.yaml) documents every setting. `pubpkg serve -h` lists the flags and environment variables.

| Setting | Environment variable | Default |
| --- | --- | --- |
| `server.addr` | `PUBPKG_SERVER_ADDR` | `:4000` |
| `server.public_url` | `PUBPKG_SERVER_PUBLIC_URL` | derived from the request |
| `server.trusted_proxies` | `PUBPKG_SERVER_TRUSTED_PROXIES` (comma-separated) | none |
| `server.shutdown_timeout` | `PUBPKG_SERVER_SHUTDOWN_TIMEOUT` | `30s` |
| `log.level` | `PUBPKG_LOG_LEVEL` | `info` |
| `log.format` | `PUBPKG_LOG_FORMAT` | `json` |
| `database.driver` | `PUBPKG_DATABASE_DRIVER` | `sqlite` |
| `database.path` | `PUBPKG_DATABASE_PATH` | `data/pubpkg.db` |
| `storage.driver` | `PUBPKG_STORAGE_DRIVER` | `fs` |
| `storage.path` | `PUBPKG_STORAGE_PATH` | `data/blobs` |
| `auth.read` | `PUBPKG_AUTH_READ` | `private` |
| `auth.create_packages` | `PUBPKG_AUTH_CREATE_PACKAGES` | `members` |
| `auth.local_login` | `PUBPKG_AUTH_LOCAL_LOGIN` | `true` |
| `auth.session_lifetime` | `PUBPKG_AUTH_SESSION_LIFETIME` | `168h` |
| `auth.max_token_lifetime` | `PUBPKG_AUTH_MAX_TOKEN_LIFETIME` | `0s` (no limit) |
| `auth.admin_emails` | `PUBPKG_AUTH_ADMIN_EMAILS` (comma-separated) | none |
| `auth.oidc.issuer` | `PUBPKG_AUTH_OIDC_ISSUER` | none (OIDC off) |
| `auth.oidc.client_id` | `PUBPKG_AUTH_OIDC_CLIENT_ID` | none |
| `auth.oidc.client_secret` | `PUBPKG_AUTH_OIDC_CLIENT_SECRET` | none |
| `auth.oidc.name` | `PUBPKG_AUTH_OIDC_NAME` | `single sign-on` |
| `auth.oidc.scopes` | `PUBPKG_AUTH_OIDC_SCOPES` (comma-separated) | `email, profile` |
| `auth.oidc.allowed_domains` | `PUBPKG_AUTH_OIDC_ALLOWED_DOMAINS` (comma-separated) | none |
| `auth.oidc.groups_claim` | `PUBPKG_AUTH_OIDC_GROUPS_CLAIM` | `groups` |
| `auth.oidc.allowed_groups` | `PUBPKG_AUTH_OIDC_ALLOWED_GROUPS` (comma-separated) | none |
| `auth.oidc.admin_groups` | `PUBPKG_AUTH_OIDC_ADMIN_GROUPS` (comma-separated) | none |
| `auth.oidc.sync_groups` | `PUBPKG_AUTH_OIDC_SYNC_GROUPS` | `false` |
| `upstream.mode` | `PUBPKG_UPSTREAM_MODE` | `proxy` |
| `upstream.url` | `PUBPKG_UPSTREAM_URL` | `https://pub.dev` |
| `upstream.cache_ttl` | `PUBPKG_UPSTREAM_CACHE_TTL` | `10m` |
| `upstream.offline` | `PUBPKG_UPSTREAM_OFFLINE` | `false` |
| `upstream.allow` | `PUBPKG_UPSTREAM_ALLOW` (comma-separated) | none |
| `upstream.deny` | `PUBPKG_UPSTREAM_DENY` (comma-separated) | none |
| `upstream.archive_hosts` | `PUBPKG_UPSTREAM_ARCHIVE_HOSTS` (comma-separated) | none |
| `upstream.max_archive_size` | `PUBPKG_UPSTREAM_MAX_ARCHIVE_SIZE` | `256MiB` |
| `publish.max_archive_size` | `PUBPKG_PUBLISH_MAX_ARCHIVE_SIZE` | `100MiB` |
| `publish.upstream_name_check` | `PUBPKG_PUBLISH_UPSTREAM_NAME_CHECK` | `false` |
| `publish.rules.name_pattern` | `PUBPKG_PUBLISH_RULES_NAME_PATTERN` | none |
| `publish.rules.uploader_domains` | `PUBPKG_PUBLISH_RULES_UPLOADER_DOMAINS` (comma-separated) | none |
| `publish.rules.forbid_git_dependencies` | `PUBPKG_PUBLISH_RULES_FORBID_GIT_DEPENDENCIES` | `false` |
| `publish.rules.forbid_path_dependencies` | `PUBPKG_PUBLISH_RULES_FORBID_PATH_DEPENDENCIES` | `false` |
| `publish.rules.allowed_dependency_hosts` | `PUBPKG_PUBLISH_RULES_ALLOWED_DEPENDENCY_HOSTS` (comma-separated) | none |
| `publish.rules.no_prerelease` | `PUBPKG_PUBLISH_RULES_NO_PRERELEASE` (comma-separated) | none |
| `publish.webhook.url` | `PUBPKG_PUBLISH_WEBHOOK_URL` | none |
| `publish.webhook.secret` | `PUBPKG_PUBLISH_WEBHOOK_SECRET` | none |
| `publish.webhook.timeout` | `PUBPKG_PUBLISH_WEBHOOK_TIMEOUT` | `10s` |
| `ui.title` | `PUBPKG_UI_TITLE` | `pubpkg` |
| `ui.tagline` | `PUBPKG_UI_TAGLINE` | a built-in sentence |
| `ui.logo` | `PUBPKG_UI_LOGO` | the built-in mark |
| `ui.colors.primary`, `primary_dark`, `header`, `banner`, `footer` | `PUBPKG_UI_COLORS_PRIMARY`, … | the built-in colours |
| `ui.templates_dir` | `PUBPKG_UI_TEMPLATES_DIR` | none |
| `ui.static_dir` | `PUBPKG_UI_STATIC_DIR` | none |

## Development

```sh
make test    # tests
make race    # tests with the race detector
make lint    # gofmt, go vet, staticcheck, govulncheck
make cross   # compile every release target
make fuzz    # fuzz the parsers
make e2e     # drive the built binary with the real dart and flutter clients
```

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).

The version-ordering tests are adapted from Dart's `pub_semver` package; its license is in [internal/pubsemver/LICENSE.pub_semver](internal/pubsemver/LICENSE.pub_semver).
