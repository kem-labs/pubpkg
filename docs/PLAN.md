# pubpkg — project plan

Status: M0 (foundations), M1 (core registry), M2 (identity and access control), M3 (web interface) and M4 (upstream proxy and cache) were built on 2026-12-23, and M5 (production readiness) on 2026-12-24. M6 (extras and 1.0) is built; this is version 1.0.0.

pubpkg is a self-hosted package repository for Dart and Flutter, written in Go. It is an alternative to [unpub](https://github.com/pd4d10/unpub) for teams that want to host private packages on their own infrastructure.

This document covers what unpub does today, where it falls short, what pubpkg will do instead, and the order in which to build it.

## 1. Review of unpub

### 1.1 State of the project

| | |
| --- | --- |
| Last code commit on `master` | November 2022 |
| Last published release | 2.0.0 (mid-2021), which does not compile on Dart ≥ 2.16 without patching (#67) |
| Open issues / open PRs | 38 / 5 |
| Stars / forks | 482 / 156 |
| License | MIT |

The project is effectively unmaintained. People are still asking whether it is usable (PR #97, 2024) and advertising replacements in its issue tracker (#103, 2026).

### 1.2 How it is built

unpub is about 1,750 lines of Dart in four packages:

- **`unpub`**: a `shelf` HTTP server in one file (`app.dart`). It has two extension points: `MetaStore` (only MongoDB is implemented) and `PackageStore` (local files, or S3 via `unpub_aws`).
- **`unpub_web`**: an AngularDart single-page app, compiled to JavaScript and checked into the server as a Dart string literal.
- **`unpub_auth`**: a CLI that runs a Google OAuth flow and prints an access token to pipe into `dart pub token add`.
- **`unpub_aws`**: the S3 package store.

Routes it serves:

| Route | Purpose |
| --- | --- |
| `GET /api/packages/<name>` | List versions (redirects to pub.dev if the package is unknown) |
| `GET /api/packages/<name>/versions/<version>` | One version (deprecated in the spec) |
| `GET /packages/<name>/versions/<version>.tar.gz` | Download |
| `GET /api/packages/versions/new`, `POST .../newUpload`, `GET .../newUploadFinish` | Publish |
| `POST/DELETE /api/packages/<name>/uploaders` | Manage uploaders |
| `GET /packages/<name>.json` | Version list used by Melos |
| `GET /webapi/packages`, `GET /webapi/package/<name>/<version>` | Web UI data |
| `GET /badge/<v\|d>/<name>` | Redirect to shields.io |

### 1.3 Problems found in the code

These come from reading the source, not only from the issue tracker.

**Security**
- Reads need no authentication at all. Anyone who can reach the server can download every package.
- Every authenticated request calls Google's `tokeninfo` endpoint. The server cannot work without outbound access to Google, and identity is tied to Google accounts.
- `unpub_auth` ships a Google OAuth client ID and secret, base64-encoded in source.
- Unknown packages are answered with a 302 to pub.dev. Older clients followed the redirect with their token attached (PR #41), and first-time publishes fail (#13, #61).
- Search input is interpolated into a MongoDB regex and into a field path without escaping.
- CORS is `*` for everything.
- Any authenticated Google user can publish a new package name. The only guard is an optional Dart callback (`uploadValidator`) that requires writing your own server entry point.

**Correctness**
- The upload is buffered fully in memory, then gunzipped and untarred in memory, with no size limit.
- The duplicate-version check and the write are separate steps, so two concurrent publishes can both succeed.
- The tarball is written to storage before the metadata. A failed metadata write leaves an orphan file.
- Upload errors are passed to the client as a query string on a redirect (`newUploadFinish?error=...`), which produces unreadable errors (#91, #95).
- `latest` is the highest version including pre-releases (there is a `TODO` for this). The web listing uses insertion order instead of version order.
- Platform tags are hardcoded guesses.
- Responses lack `archive_sha256`, `published`, `retracted` and `isDiscontinued`, so the client cannot verify downloads.
- Public URLs are derived by `Uri.resolve`, which drops subpaths and breaks when the configured origin has no scheme (#82, #86).

**Operations**
- Requires MongoDB, through an unofficial driver that does not work with MongoDB ≥ 5.1 (#90, #93).
- Requires a Dart SDK on the server and a `pub global activate` install that breaks as the SDK moves (#67, #77, #92).
- No official Docker image, no health check, no metrics, no structured logs, no backup story.
- The web UI loads its stylesheet from pub.dev, so it breaks offline or whenever pub.dev changes its CSS (PR #29).
- The UI cannot be customised because the source of truth is a minified blob (#99).

## 2. Goals

1. **Full compliance with the [Hosted Pub Repository Specification v2](https://github.com/dart-lang/pub/blob/master/doc/repository-spec-v2.md)**, verified by running the real `dart pub` and `flutter pub` clients in CI.
2. **One static binary, no required services.** `pubpkg serve` works with an embedded SQLite database and a local directory. PostgreSQL and S3-compatible storage are options for larger deployments.
3. **Private by default.** Token authentication as the spec defines it, sign-in through any OIDC provider, and per-package permissions.
4. **Every open unpub issue and PR is either fixed by design or answered in the docs** (section 6).
5. **Usable offline and air-gapped**: no runtime dependency on pub.dev, Google, shields.io or any CDN.

### Non-goals for 1.0

- Being a general artifact repository (npm, Maven, and so on).
- Reproducing pub.dev's scoring (pana), likes and popularity.
- A Dart API for embedding. Extension is through configuration, webhooks and the Go interfaces.

## 3. Architecture

### 3.1 Overview

```
                  dart pub / flutter pub / melos / browser
                                   |
                        reverse proxy (optional)
                                   |
        +--------------------------+--------------------------+
        |                    pubpkg (Go)                      |
        |                                                     |
        |  HTTP layer: pub v2 API | management API | web UI   |
        |  middleware: request id, logging, auth, rate limit  |
        |                                                     |
        |  services: registry | auth | policy | upstream |    |
        |            search | stats | audit | webhooks        |
        |                                                     |
        |  MetaStore           BlobStore         Identity     |
        +-----|-------------------|-----------------|---------+
              |                   |                 |
     SQLite or PostgreSQL   filesystem or S3   local users, OIDC
```

### 3.2 Technology choices

| Area | Choice | Reason |
| --- | --- | --- |
| Language | Go, `CGO_ENABLED=0` | Static binary that runs on old distros (#6) and cross-compiles easily |
| HTTP | `net/http` with the standard `ServeMux` | Method and wildcard routing is built in; fewer dependencies |
| Default metadata store | SQLite via `modernc.org/sqlite` (pure Go) | No external service; FTS5 for search (confirm FTS5 is available in M0) |
| Scalable metadata store | PostgreSQL via `pgx` | Multiple replicas, managed databases |
| Migrations | Embedded SQL files, applied at startup | One schema history per dialect |
| Blob store | Filesystem, or S3-compatible (AWS S3, MinIO, R2, GCS interop) | Covers what `unpub_aws` did; signed-URL redirects for downloads |
| Config | YAML file, `PUBPKG_*` environment variables, flags | Environment variables suit containers |
| Logging / metrics | `log/slog` JSON, Prometheus `/metrics`, `/healthz`, `/readyz` | Standard operations tooling |
| Web UI | Server-rendered `html/template`, embedded with `go:embed`, small amount of plain JS | No Node toolchain, works under a subpath, templates can be overridden (#99) |
| Markdown | `goldmark` + HTML sanitiser + syntax highlighting | README and changelog rendering |
| Releases | GoReleaser: binaries, multi-arch image on GHCR, checksums, SBOM | Reproducible releases (#65) |

MongoDB is not supported as a store. It is the source of several unpub issues and adds an operational dependency that a package index does not need.

### 3.3 Repository layout

```
cmd/pubpkg/            main, CLI commands
internal/
  api/pub/             spec v2 endpoints
  api/manage/          management API (tokens, users, packages, policy)
  web/                 UI handlers, templates, static assets
  registry/            publish, list, download, retract, discontinue
  archive/             tarball reading and validation
  pubspec/             pubspec parsing and validation
  pubsemver/           Dart-compatible version parsing and ordering
  auth/                tokens, sessions, OIDC, local users
  policy/              permissions and publish rules
  upstream/            pub.dev proxy and cache
  store/meta/          MetaStore interface, sqlite/, postgres/
  store/blob/          BlobStore interface, fs/, s3/
  search/  stats/  audit/  webhook/  config/  server/
deploy/                Dockerfile, compose files, Helm chart, systemd unit
docs/                  user and operator documentation
e2e/                   tests that drive the real dart and flutter clients
```

### 3.4 Data model

- `packages`: name, created/updated, discontinued flag, `replaced_by`, visibility, download count
- `versions`: package, version, canonical version, pubspec (JSON and original YAML), readme, changelog, example, archive SHA-256 and size, uploader, published time, retracted flag. Unique on (package, canonical version).
- `users`: email, display name, role (`admin`, `member`), source (`local`, `oidc`), disabled flag
- `groups` and `group_members`
- `package_permissions`: package or name pattern, subject (user or group), level (`read`, `publish`, `admin`)
- `tokens`: owner, name, SHA-256 of the token, scopes, optional package pattern, expiry, last used
- `upstream_cache`: package, cached listing, ETag, fetched time
- `download_stats`: package, version, day, count
- `audit_log`: time, actor, action, target, details
- `advisories`: package, OSV document, updated time

## 4. Features

### 4.1 Pub API

- `GET /api/packages/<package>` with `archive_sha256`, `published`, `retracted`, `isDiscontinued`, `replacedBy`, `advisoriesUpdated`, and `ETag` / `If-None-Match`.
- `latest` is the highest stable version, falling back to the highest pre-release only when no stable version exists.
- Publish flow: `GET /api/packages/versions/new` → multipart `POST` → `204` with `Location` → finalize `GET`. Errors are returned as `{"error": {"code", "message"}}` with a proper status, never through a redirect.
- `GET /api/packages/<package>/advisories` in OSV format.
- Deprecated endpoints kept for old clients: `/api/packages/<package>/versions/<version>` and `/packages/<package>/versions/<version>.tar.gz`. Versions containing `+` are handled in both encoded and raw form.
- `401` and `403` responses carry `WWW-Authenticate: Bearer realm="pub", message="..."` with a link to the token page, as the spec requires. `403` is used when the token is valid but lacks permission, so the client does not delete it.
- Responses use `Content-Type: application/vnd.pub.v2+json`.
- Compatibility: `/packages/<package>.json` for Melos (#81). Paths under `/api/` and paths ending in `.json` never return HTML.
- Attestation upload (`attestationUrl`) is omitted until it is implemented, which is what the spec asks of servers that do not support it.

### 4.2 Publishing pipeline

1. Authenticate and check the `publish` scope before reading the body.
2. Stream the multipart body to a temporary file, hashing as it goes, with a configurable size limit (default 100 MiB).
3. Read the tarball with limits on entry count, entry size and total uncompressed size. Nothing is extracted to disk.
4. Parse and validate `pubspec.yaml`: package name, version, SDK constraints, dependency shapes.
5. Apply publish policy (4.4).
6. Store the blob under its content hash, then insert the version row in one transaction. The unique constraint makes a concurrent duplicate fail cleanly.
7. Record the audit entry, update the search index, fire webhooks.

Published versions are immutable. Admins can retract, discontinue or delete; all three are audited.

### 4.3 Authentication

- **Tokens**, as the spec describes: opaque, shown once, named, scoped (`read`, `publish`, `admin`), optionally limited to a package pattern, with expiry and last-used time. Only a hash is stored. Format `pubpkg_<random>`, within the character set the spec allows.
- **Sign-in for the web UI**: local accounts (an admin is bootstrapped on first run) and any OIDC provider (Google, Microsoft Entra, Okta, Keycloak, GitLab, and so on). Access can be restricted by email domain or by a group claim. Group claims can map to pubpkg groups.
- **Users create their own tokens** in the UI and paste them into `dart pub token add <url>`.
- **CI**: service tokens used through `dart pub token add <url> --env-var NAME`.
- **Trusted publishing** (later): accept OIDC tokens issued by GitHub Actions or GitLab CI, matched to a repository and ref, so CI needs no stored secret.
- **`pubpkg login`** (later): a device-flow helper that obtains a token and hands it to `dart pub token add`, replacing `unpub_auth`.

The server never calls an identity provider on the request path. Token checks are local.

### 4.4 Authorization and policy

- **Read access mode**: `private` (a token is required to read; the default) or `public` (anonymous read).
- **Per-package permissions** for users and groups at `read`, `publish` or `admin` level. The unpub-compatible uploader endpoints map onto these.
- **Name-pattern rules**, for example "group `mobile` may publish `acme_*`". This is the declarative replacement for `uploadValidator`.
- **Publish rules**: required name prefix or regex, allowed uploader domains, forbid `git` and `path` dependencies, forbid dependencies on hosts outside an allow-list, maximum archive size, forbid pre-release versions on protected packages.
- **Dependency-confusion guard**: optionally refuse to publish a name that exists upstream, and always prefer the local package over upstream for a name that exists locally.
- **Validation webhook**: an optional HTTP call with the pubspec and uploader that can reject a publish, for rules that configuration cannot express.

### 4.5 Upstream (pub.dev) handling

Configured by `upstream.mode`:

| Mode | Behaviour for packages not hosted locally |
| --- | --- |
| `off` | `404`. For teams that reference pubpkg per dependency with `hosted:`. |
| `proxy` (default) | Fetch the listing from upstream server-side, rewrite `archive_url` to point at pubpkg, cache listings with ETag and a TTL, and cache tarballs permanently in the blob store. |
| `redirect` | unpub's behaviour: answer with a `302` to upstream. Not recommended. |

Proxy mode lets teams set `PUB_HOSTED_URL` to pubpkg and get private packages and pub.dev packages from one place (#32, #62). Client tokens are never forwarded upstream. The upstream URL is fixed in configuration, so it cannot be used to make the server fetch arbitrary hosts. `pubpkg mirror` pre-fetches a list of packages, or the contents of a `pubspec.lock`, for air-gapped sites. An allow/deny list can restrict which upstream packages are served.

### 4.6 URLs and reverse proxies

- `public_url` sets the external base URL, including any subpath. It is validated at startup and must be absolute with a scheme (#86).
- Without it, the URL is derived from `Forwarded` / `X-Forwarded-Proto` / `-Host` / `-Prefix`, and only from proxies in `trusted_proxies`.
- Every generated URL (archive, upload, finalize, UI links, assets) is built from that base. Subpath deployment is covered by an e2e test (#82).
- Optional built-in TLS from certificate files. The spec only allows tokens over HTTPS, so the docs cover TLS termination for nginx, Caddy, Traefik and Apache.

### 4.7 Web UI

- Package list and search with filters: `uploader:`, `dependency:`, SDK and platform.
- Package page: README, changelog, example, install snippet (with the correct `hosted:` block), versions, dependencies, dependents, uploaders, download chart, and a working download link (#79).
- Account page: tokens. Package admin: uploaders, retract, discontinue. Site admin: users, groups, policy, audit log, upstream cache.
- All CSS, fonts and scripts are embedded. Nothing loads from pub.dev or a CDN.
- Branding through configuration (title, logo, colours). Templates and static files can be overridden from a directory.
- Badges are rendered locally as SVG (`/badge/v/<name>`, `/badge/d/<name>`), keeping unpub's URLs.
- Platform and SDK tags are derived from the pubspec (`flutter.plugin.platforms`, SDK constraints), not guessed.

### 4.8 API documentation (dartdoc)

Two ways to provide docs for a version, served under `/documentation/<package>/<version>/`:

1. **Upload from CI**: `pubpkg docs upload` sends the output of `dart doc`. No code runs on the server. Built first.
2. **Server-side generation**: an optional worker that runs `dart doc` in an isolated container when a Dart SDK is configured. Built later, off by default.

### 4.9 Operations

- `pubpkg serve`, `pubpkg admin ...` (users, tokens, packages), `pubpkg mirror`, `pubpkg backup` / `restore`, `pubpkg doctor`, `pubpkg version`.
- Docker image (non-root, minimal base), compose examples (single node; PostgreSQL + MinIO), Helm chart, systemd unit.
- Graceful shutdown, request timeouts, rate limiting on sign-in and token endpoints.
- Webhooks on publish, retract and discontinue, with a Slack-compatible format.
- Download statistics buffered in memory and flushed in batches.

## 5. Testing

- **Unit tests** for `pubsemver` (ported from the cases in Dart's `pub_semver`), pubspec parsing, archive validation, policy evaluation and URL building.
- **Store contract tests**: one suite run against SQLite, PostgreSQL, filesystem and MinIO.
- **End-to-end tests with real clients**: `dart pub publish`, `get`, `upgrade`, `token add`, `flutter pub get` and `melos publish` against a running server. Matrix: the oldest supported Dart SDK, current stable, beta.
- **Proxy tests**: the same e2e suite behind nginx at a subpath and with TLS.
- **Fuzzing** of the tarball, pubspec and version parsers.
- **Regression tests named after unpub issues**, one per row in section 6 that describes a bug.
- **Upstream tests** against a fake pub.dev, plus a small scheduled job against the real one.
- CI: `go vet`, `staticcheck`, `govulncheck`, race detector, coverage.

Supported clients: Dart 2.19 and later (token authentication arrived in 2.15), with Dart 3.x as the main target. Confirm the lower bound in M1 once the e2e matrix runs.

## 6. unpub issues and pull requests

Every issue and PR open on 2026-12-23. "By design" means the architecture removes the cause; the milestone says when it lands.

### 6.1 Open issues

| # | Title (short) | Cause | pubpkg answer | Milestone |
| --- | --- | --- | --- | --- |
| 103 | Project looks unmaintained | No maintenance | An actively released alternative with automated releases | M0 |
| 99 | Can I modify the UI? | UI is a compiled blob | Readable templates, override directory, branding config | M3 |
| 95 | Upload fails: "Bad multipart ending" | Fragile multipart parsing; error hidden in a redirect | Standard multipart reader, streamed; direct error responses; regression test | M1 |
| 93 | "Accessing MongoDB over HTTP on the native driver port" | Outdated unofficial MongoDB driver | No MongoDB | M1 |
| 92 | `make build` fails, missing `pub` binary | Build depends on old Dart tooling | Prebuilt binaries and image; `go build` from source | M0 |
| 91 | `newUploadFinish?error=HandshakeException` | Probably the server-side call to Google or storage failing during upload (not confirmed in the issue) | No external call on the request path; errors returned directly | M1 |
| 90 | Publish fails on MongoDB 6 | Legacy opcodes removed in MongoDB 5.1 | No MongoDB | M1 |
| 88 | Provide your own OAuth provider | Google is hardcoded | Generic OIDC | M2 |
| 87 | Automatic API documentation | Not implemented | dartdoc upload, and optional generation on the server | M6 |
| 86 | "Cannot use origin without a scheme" | `--proxy-origin` accepted without a scheme | `public_url` validated at startup | M1 |
| 82 | Reverse proxy does not work for a subpath | URLs and assets assume `/` | Base path applied to every URL and asset; e2e test at a subpath | M1 (API), M3 (UI) |
| 81 | Melos publish fails with HTML response | Probably `/packages/<name>.json` falling through to the HTML page (not confirmed in the issue) | Endpoint implemented; JSON paths never return HTML; Melos in the e2e matrix | M1 |
| 79 | Download button gives a wrong link | UI builds the wrong URL | UI uses `archive_url`; UI test | M3 |
| 77 | `unpub --database` crashes | `pub global run` failure in the Dart tooling | No Dart runtime needed | M0 |
| 69 | Publish fails, connection refused | Upload URL built from the wrong host | `public_url` and trusted forwarded headers | M1 |
| 67 | `String?` compile error | Release incompatible with newer Dart | Compiled binary | M0 |
| 65 | Pre-release on pub.dev? | No release cadence | Tagged, automated releases | M0 |
| 62 | Package caching | Not implemented | Upstream proxy with cache; `mirror` for offline | M4 |
| 61 | New package upload returns 401 | Unknown package redirected to pub.dev | API never redirects to upstream | M1 |
| 56 | "Transfer-Encoding: Chunked on HTTP 1.0" | Dart HTTP server behind an HTTP/1.0 proxy | Go's server handles HTTP/1.0; downloads send `Content-Length`; nginx e2e test | M1 |
| 55 | Fine-grained access permissions | Not implemented | Roles, groups, per-package and pattern permissions, private read mode | M2 |
| 54 | Auth by package name and version | Not implemented | Package-pattern permissions and token scopes; pre-release rules | M2 |
| 52 | Temporary auth solution for Dart 2.15 | Workaround CLI | Native token authentication | M1 |
| 49 | Dart 2.15 does not send OAuth credentials | Client change | Native token authentication | M1 |
| 45 | unpubd installer | Hard to install | Single binary, image, compose, Helm | M0, M5 |
| 44 | Documentation on how to use it | Thin docs | Quick start, publishing guide, consuming guide | M1 |
| 40 | Difference from pub_server? | Question | Comparison page in docs | M5 |
| 39 | How to use it on the client side | Thin docs | Client guide; install snippet on every package page | M1, M3 |
| 37 | "missing authorization header" | Auth flow broken after client change | Native tokens; `401` message says how to get one | M1 |
| 36 | Token auth for third-party repositories | Not implemented | Implemented as the spec describes | M1 |
| 32 | Cache/proxy upstream dependencies | Not implemented | Upstream proxy with `archive_url` rewriting, as the issue proposes | M4 |
| 25 | `RangeError` on publish | Empty or invalid gzip body not checked | Archive validation with a clear error; fuzz tests | M1 |
| 24 | `fold` called on null | No multipart file part found | Missing `file` part returns `400` with a message | M1 |
| 13 | Upload returns 302 | Unknown package redirected to pub.dev | API never redirects to upstream | M1 |
| 8 | Fork pub-dev and self-host it? | Question | Comparison page in docs | M5 |
| 6 | Deploy on CentOS 6? | Dart runtime needs a newer glibc | Static binary with no libc dependency | M0 |
| 5 | Who's using unpub? | Community thread | `ADOPTERS.md` | M5 |
| 1 | Fix Travis build | Stale CI | GitHub Actions from the first commit | M0 |

### 6.2 Open pull requests

| # | Title | pubpkg answer | Milestone |
| --- | --- | --- | --- |
| 101 | Add Dockerfile and docker-compose | Official multi-arch image and compose files | M0, M5 |
| 97 | Update deps for newer MongoDB | No MongoDB | M1 |
| 89 | Custom OAuth provider, with an allow/deny hook per request | Generic OIDC plus the policy engine | M2 |
| 41 | Make upstream optional | `upstream.mode: off` | M1 |
| 29 | Fix header whitespace by serving the stylesheet locally | All assets embedded | M3 |

## 7. Milestones

Each milestone ends in a tagged release that is usable on its own.

### M0 — Foundations (done)
- Repository scaffold, license, contribution guide, code of conduct, security policy.
- CI (lint, test, race, vulnerability check), GoReleaser producing binaries, and a release workflow that builds the image. The workflows have not run yet because the repository is not on GitHub.
- Config loading, logging, HTTP server skeleton, health endpoints.
- `MetaStore` and `BlobStore` interfaces with SQLite and filesystem implementations and contract tests.
- `pubsemver` package with ported tests.

### M1 — Core registry (v0.1) (done)
- Spec v2 list, download and publish, including `archive_sha256`, ETags and the deprecated endpoints.
- Archive and pubspec validation; atomic publish.
- Token authentication with tokens created from the CLI; `private` and `public` read modes.
- `public_url`, forwarded headers, subpath support for the API.
- `upstream.mode` `off` and `redirect`.
- Melos endpoint.
- e2e suite with real Dart and Flutter clients, including reverse-proxy and subpath runs.
- Quick-start, publishing, client and reverse-proxy docs.

Notes on what was built:
- **Upload errors arrive at the finalize step.** The dart client shows a server's message only for the finalize request; an error on the upload itself reaches the user as a bare "Failed to upload the package." So a refused upload (too large, empty) is answered with 204 and its reason is stored for the finalize request to report.
- **Any `publish` token may publish any package.** This was true of M1 only; M2 added ownership and per-package permissions.
- **Package names are strict:** lowercase letters, digits and underscores, at most 64 characters, not a Dart reserved word.
- **`upstream.mode` defaulted to `off`** until the caching proxy of M4 existed; since M4 the default is `proxy`, as section 8 proposed.
- **Example files are not extracted** from archives yet; that moves to M3 with the web interface that shows them.
- **nginx and Melos are part of the e2e suite.** Real nginx 1.31 runs in front of the server in three setups: at the root with `public_url`, under a path passed through unchanged, and under a path stripped by nginx with forwarding headers. Melos 8 lists unpublished packages and publishes a workspace, at the root and under a path. Melos 8 uses the standard `/api/packages/<package>` endpoint and the `dart pub` token store; the older `/packages/<package>.json` endpoint is kept for tools that still use it and is covered by Go tests only.

### M2 — Identity and access control (v0.2) (done)
- Users, groups, roles; local accounts and OIDC sign-in; sessions with CSRF protection.
- Management API for tokens, users, groups and permissions, with an OpenAPI description.
- Per-package and pattern permissions; unpub-compatible uploader endpoints.
- Publish rules, dependency-confusion guard, validation webhook.
- Audit log.
- A minimal token page so users can sign in and create a token.

Notes on what was built:
- **The first publisher owns the package.** They get an `admin` grant in the same transaction as the publish, so two people racing to create one package cannot both become owners. `auth.create_packages` chooses between `members` (any user may create, the default) and `granted` (a grant must already cover the name).
- **Three read modes:** `public`, `private` (any token) and `restricted` (a grant per package).
- **Grants** go to a user or a group, at `read`, `publish` or `admin` level, on a package name or a pattern with `*`. Patterns are deliberately simple; they are not regular expressions.
- **Tokens belong to users** and are capped by what the user may do, by a scope (`read`, `publish`, `admin`) and optionally by a package pattern. Existing M1 tokens are migrated: one user per distinct token owner.
- **An uploader is a package administrator.** The uploader endpoints give and remove an `admin` grant on the one package. The user must already exist.
- **Administration is the CLI and the management API.** `pubpkg user`, `group`, `grant` and `token` commands, and `/api/v1` with a handwritten OpenAPI file that a test keeps in step with the routes. The web pages cover sign-in, a person's own tokens and their password; the administration pages are M3.
- **Managing needs the `admin` scope.** A `publish` token cannot change who has access, even for a package its user administers.
- **OIDC accounts are matched by email address.** A sign-in is refused when the provider reports the address as unverified. `admin_groups` and `sync_groups` let roles and group membership follow the provider; groups are never created automatically.
- **The upstream name check and the webhook fail closed:** when either cannot be reached, the publish is refused. The name check applies to new package names only.
- **Refusals are answered with 400, not 502,** when an outside check could not be made, because the dart client retries 5xx answers.
- **Password sign-in is rate limited in memory,** per account and per client address. Since M5 the counts are kept in the database, so they hold across processes and restarts.
- **`pubpkg login`** (the device-flow helper of section 4.3) stays in M6; the account page shows the `dart pub token add` command instead.
- **e2e additions:** ownership and refusals as the dart client shows them, restricted read through a group set up over the management API, publish rules, the pub.dev name check, the webhook, and browser sign-in under a path behind a proxy. OIDC is tested against a pretend provider in Go tests, not against a real one.

### M3 — Web UI (v0.3) (done)
- Package list, search, package page, versions, account and admin pages.
- Markdown rendering, local badges, branding and template overrides.
- Search index (FTS5) and derived tags.
- Download statistics.

Notes on what was built:
- **The pages follow pub.dev's layout** for the start page, the list with its filters and the package page with its tabs and information column, in a stylesheet written for pubpkg. Nothing is loaded from pub.dev or any other site (PR #29), system fonts stand in for Google Sans, and the Dart and pub.dev logos are not used. Light and dark themes, and a layout for phones.
- **Versions and downloads replace likes and points.** pub.dev's scores come from its own analysis and community; the score box shows the number of versions and the downloads of the past 30 days.
- **SDK and platform labels are derived without a Dart SDK:** from `platforms:` in the pubspec, from a plugin's declared platforms, and for Dart packages from the `dart:` libraries that `lib/` imports. The license is recognised from the text of the license file.
- **Search** is SQLite FTS5 over the name, description and the latest README, with `sdk:`, `platform:`, `topic:`, `dependency:`, `license:`, `uploader:` and `is:plugin` filters. What a person may not read is absent from results and counts, and its page is the same "not found" as for a package that does not exist.
- **Download counts** are per day and version, buffered in memory and written every ten seconds and at shutdown. Nothing about who downloaded is stored.
- **Markdown** is rendered with goldmark and filtered with bluemonday; code is highlighted with chroma. The pages run under a content security policy without inline script or style.
- **Browsers can download** archives with their session (#79), and every address in a page is built from the public base URL, which an e2e test checks behind nginx under a path (#82).
- **Branding** (#99): `ui.title`, `ui.logo`, `ui.colors`, and directories whose templates and static files replace the built-in ones. A replacement that does not parse stops the server at start.
- **Administration pages** for users, groups, access and the audit log, and an Admin tab on each package for the people who administer it.
- **Upgrading** from an M2 database reads each archive once in the background to fill in examples, licenses and labels.
- **Not in this milestone:** the buttons to retract and discontinue on a package's Admin tab. They come with the retraction feature itself.

### M4 — Upstream proxy and cache (v0.4) (done)
- `upstream.mode: proxy` with listing and tarball caches.
- `pubpkg mirror`, allow/deny lists, cache management in the admin UI.
- Advisories endpoint, passing through upstream advisories for cached packages.

Notes on what was built:
- **`proxy` is now the default mode** (#32, #62). A client whose `PUB_HOSTED_URL` names pubpkg gets private and public packages from it; `archive_url` is rewritten to this server, so `pubspec.lock` names nothing else. `off` and `redirect` remain.
- **Hosted names always win.** A package hosted here is never looked up upstream, not even for a version it lacks.
- **The cache:** a list of versions is served for `upstream.cache_ttl` (10 minutes) and then revalidated with its ETag; archives are fetched on first download, checked against the SHA-256 of the list, and kept in blob storage under `upstream/`; "no such package" is believed for at most a minute. Concurrent requests for the same thing share one fetch.
- **When upstream is away,** cached packages keep being served, uncached ones answer 502 (which the dart client retries), and upstream is left alone for 30 seconds after a failure.
- **`upstream.offline`** serves only the cache. **`pubpkg mirror`** fills it from one or more `pubspec.lock` files, checking the lock file's checksums, or by package name and version. Named packages are copied without their dependencies; a lock file is the way to copy everything a build needs.
- **Safety:** the upstream address is fixed in configuration; archives are fetched only from its host or `upstream.archive_hosts`; redirects to other hosts, or from https to http, are refused; client tokens and cookies are never forwarded; only the package name and `pubpkg/<version>` are sent.
- **`upstream.allow` and `upstream.deny`** decide which names may come from upstream. Denying the team's own prefix closes dependency confusion and keeps private names from being sent upstream; the documentation says so prominently.
- **Reading upstream packages** follows `auth.read`. A token limited to some packages may read them too, since they are public.
- **Advisories:** `GET /api/packages/<package>/advisories` passes upstream's document through and caches it; packages hosted here have none.
- **Cache management:** an Upstream cache page for administrators (list, totals, check now, remove, fetch by name) and `GET/DELETE /api/v1/upstream/packages` and `POST .../refresh` in the management API, all audited.
- **Tested with the real client:** e2e scenarios put one pubpkg behind another as upstream, stop the upstream, fill an offline server from a lock file, and run the default configuration against pub.dev itself.
- **Not in this milestone:** an upstream that needs a token; automatic eviction (the cache grows until an administrator removes packages); pages and download counts for upstream packages; resolving the dependencies of packages named to `mirror`.

### M5 — Production readiness (v0.5) (done)
- PostgreSQL and S3 stores, signed-URL downloads.
- Metrics, rate limiting, backup and restore.
- Helm chart, compose examples, systemd unit, deployment and reverse-proxy guides.
- Retract, discontinue and delete; webhooks.
- Comparison page, `ADOPTERS.md`.

Notes on what was built:
- **One SQL store, two dialects.** The SQLite store became `internal/store/meta/sqlstore`, which also speaks PostgreSQL (through pgx). Statements are written once; a small dialect layer covers placeholders, full-text search (FTS5 or `tsvector`) and locking. Both run the same contract tests. A schema change needs a migration for each.
- **PostgreSQL writes one at a time.** Every write transaction takes one advisory lock, so check-then-write logic behaves as it does on SQLite; reads are not affected. Migrations take a second lock, so processes that start together do not collide.
- **S3-compatible storage** (minio-go): streaming uploads, a key prefix, path-style addressing, credentials from the configuration or the environment. `/readyz` checks that the bucket is there.
- **Signed URLs** (`storage.s3.signed_urls`): the server checks access, counts the download, and redirects to a URL that works for `signed_url_ttl`. The client's token is not sent to storage. Upstream archives are still served by pubpkg. If signing fails the archive is served directly.
- **Retract, discontinue, delete:** on the package Admin tab, with `pubpkg package ...`, and in the management API. Retracting and discontinuing need a package administrator; deleting needs a server administrator. A deleted version number is remembered and never accepted again; deleting the last version deletes the package; deleting a package frees its name and removes access given to it by name.
- **Event webhooks** (`webhooks:` in the configuration): `package.published`, `version.retracted`, `version.restored`, `package.discontinued`, `package.restored`, `version.deleted`, `package.deleted`. Signed with HMAC-SHA256, delivered in order per receiver, retried three times, never following redirects. The queue is in memory.
- **Metrics** in the Prometheus format on their own listener (`metrics.addr`), never on the public one. Routes are labelled by pattern, so no package name becomes a label.
- **Rate limit** (`server.rate_limit`): a token bucket per client address, in memory per process; 429 with `Retry-After`; health endpoints exempt.
- **Client addresses behind proxies.** With `server.trusted_proxies`, the audit log, rate limit and sign-in limits use the last `X-Forwarded-For` address that is not a trusted proxy.
- **Sign-in limits are shared:** failed attempts are counted in the database (keys hashed), falling back to memory when it cannot be reached.
- **`pubpkg backup` and `pubpkg restore`:** one tar file with a consistent SQLite snapshot and every archive, made while the server runs. Restore never overwrites and checks that every version has its archive. PostgreSQL and S3 are left to their own tools; `--storage-only` and `--database-only` cover mixed setups.
- **Deployment files** in `deploy/`: two compose examples (SQLite; PostgreSQL with MinIO), a hardened systemd unit, and a Helm chart that refuses more than one replica without PostgreSQL and S3.
- **Docs:** deployment, storage, operations, webhooks, managing packages, and a comparison with unpub, pub_server, pub-dev, git dependencies and general artifact repositories (#40, #8); `ADOPTERS.md` (#5).
- **Tested with the real client:** retraction (a new resolution avoids the version; a locked one keeps it with a warning), discontinuation, deletion and the refusal to republish, and S3 storage with and without signed URLs against an in-process S3 stand-in.
- **Run against the real things:** the store contract tests pass on PostgreSQL 17 and on MinIO, and an e2e scenario runs two pubpkg processes on one database and one bucket with the dart client (publish through one, install through the other with a signed URL, retract, search, back up the bucket). That scenario needs `PUBPKG_E2E_POSTGRES_URL` and the `PUBPKG_TEST_S3_*` variables and is skipped without them. The first run on PostgreSQL found one bug, in the search ranking weights.
- **Not verified in this milestone:** the Helm chart, compose files and systemd unit have not been run; Amazon S3 itself and PostgreSQL versions other than 17 have not been tried.
- **Not in this milestone:** moving an existing SQLite database to PostgreSQL; a rate limit shared between processes; webhook deliveries that survive a restart; signed URLs for upstream archives; an official published image (the compose files build from source).

### M6 — Extras and 1.0 (done: version 1.0.0)
- dartdoc upload and hosting, and optional generation on the server (done).
- Trusted publishing from GitHub Actions and GitLab CI (done).
- `pubpkg login` with the device flow (done).
- Load test, upgrade guide, stability statement, security review (done).
- Attestation upload and verification (not built; after 1.0).

Notes on what was built:
- **Trusted publishing** (`publish.trusted`): a CI job's OpenID Connect identity token is accepted as a bearer token. The signature is checked against the issuer's keys, then audience, expiry and every claim of a rule (with `*` wildcards). A match acts as the rule's user with a publish credential limited to the rule's packages; the audit log records the job's claims. A rule without claims, or with a claim that matches everything, is refused at startup. Works for any issuer, tested end to end with the dart client against a stand-in issuer; not run on GitHub Actions or GitLab themselves.
- **API documentation** (#87): `pubpkg docs upload` sends the output of `dart doc`; it is served under `/documentation/<package>/<version>/` (and `latest`) and linked from the package page. Archives are checked (plain files only, no escaping paths, size and count limits). Because the pages contain scripts chosen by whoever may publish, every response carries a Content Security Policy that keeps a page inside its own package's documentation and forbids popups, forms and framing; checked in a real browser, including that calling the API, opening the account page and framing it are blocked. `docs.enabled: false` turns it off.
- **Generation on the server** (`docs.generate`, off by default): each published version is documented by running `dart pub get` and `dart doc` on it, one at a time, and the result is stored as an upload would be. The tools read dependencies from this server with a credential that exists only in the process. Because the tools run on what people publish, they get an environment without the server's settings, git is disabled, `dartdoc_options.yaml` is removed (it can make dartdoc run programs), and versions with git, path or foreign-host dependencies are skipped. It is not a sandbox, and the guide says so. Tested end to end with the real `dart doc` on a package with a private dependency; Flutter packages are covered by unit tests with stand-in tools only.
- **`pubpkg login`** replaces `unpub_auth` with the device flow of section 4.3: the command shows a code, a signed-in person approves it on `/device` and chooses read or publish, and the command receives a token, which it hands to `dart pub token add` (or `flutter`). Only a browser session can approve, never a token; the admin scope is not offered; an approval yields a token exactly once; codes last ten minutes. Tested end to end with the real dart client, approving and denying.
- **Load test** (`tools/loadtest`) and its result in `docs/operations.md`: on one laptop with SQLite, 268 publishes per second and about 6,000 reads per second from 64 clients, none failed, 70 MiB of memory.
- **Upgrade guide and stability statement:** `docs/upgrading.md`, `docs/stability.md`. `CHANGELOG.md` starts at 1.0.0.
- **Security review:** an independent read of the whole server before 1.0 confirmed the permission checks, CSRF protection, SQL, archive handling and secret storage, and found problems that were fixed: hosted documentation could install a service worker and act as the signed-in reader (now refused, and forbidden by the policy); generation read dependencies with a credential that saw everything (now the uploader's, per version, with a package cache per version); the open sign-in endpoint could fill the database (now bounded per client and overall); two outbound clients followed redirects; webhook addresses were logged in full. Known and documented: a documentation page can still imitate another page of the server, and an identity provider that says nothing about whether an email is verified is believed.
- **Verified on GitHub's runners** (the CI workflow, on every push): unit tests on Linux, macOS and Windows and on the oldest Go that go.mod allows; the end-to-end suite on Linux with Dart stable and beta; the store tests on PostgreSQL 17 and an S3-compatible server; the release build and the container image, which starts and reports ready; trusted publishing with a real GitHub Actions identity token; sign-in through a real OpenID Connect provider (Dex); the Helm chart (lint and render), the systemd unit (verified and started), and both Compose examples (brought up). What running there found and fixed: tests that assumed Unix error wording and permission bits, a rename that Windows refuses while another is under way, a Go patch release with known standard-library vulnerabilities, and MinIO's public container images having gone, for which the Compose example and CI now use Versity S3 Gateway.
- **Added to CI afterwards, and passing:** the end-to-end suite on Windows; the Caddy configuration of the guide; the chart installed on a kind cluster, used through its service, with the data outliving the pod; and "pubpkg login" approved in a real headless Chrome. That last one found a bug no HTTP-client test could: the pages sent `Referrer-Policy: no-referrer`, with which a browser submits a site's own forms as `Origin: null`, and the cross-site check refused them. The policy is now `same-origin`, and the tests' browser sends what browsers send.
- **Still not run anywhere:** the release workflow (it needs a tag), GitLab CI, and Amazon S3 itself. Each needs something only the maintainer can give: a release decision, or an account.
- **Attestations are left for after 1.0.** The specification makes them optional and tells a server without support to omit `attestationUrl`, which pubpkg does. A server that accepts them must verify the Sigstore bundle against the trusted root, and the current Dart client (3.12) has no way to send one, so there is nothing to test against yet.

## 8. Decisions to confirm

Defaults are chosen so work can start; each is cheap to change before M1.

| Decision | Default in this plan | Alternative |
| --- | --- | --- |
| Go module path | `github.com/kem-labs/pubpkg` (in use since M0) | Any other owner or organisation; a find-and-replace |
| License | Apache-2.0 (explicit patent grant; in use since M0) | MIT, matching unpub |
| Web UI | Server-rendered Go templates | A separate SPA (React or Flutter web) built into the binary |
| Default upstream mode | `proxy` | `off`, for the most locked-down default |
| Default read mode | `private` | `public`, matching unpub's behaviour |
| MongoDB as a store | Not supported | Add a store if adopters ask for it |
| Minimum Dart SDK tested | 2.19 | 3.0 only |

## 9. Risks

| Risk | Mitigation |
| --- | --- |
| Version ordering differs subtly from Dart's `pub_semver` | Port its test cases; compare `latest` against pub.dev for a sample of real packages |
| Client behaviour differs across Dart SDK versions | SDK matrix in e2e from M1 |
| Pure-Go SQLite performance under concurrent publishes | WAL mode, single writer, benchmark in M0; PostgreSQL for heavy use |
| Upstream proxy turns the server into a large cache | Size limits, eviction for upstream tarballs, allow-lists |
| Server-side dartdoc runs untrusted package code | Upload-from-CI first; server-side generation isolated and off by default |
| Scope: seven milestones is a lot | Each milestone ships alone; M1 + M2 already replace unpub |
