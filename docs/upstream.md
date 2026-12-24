# Public packages: the upstream proxy and cache

A Dart or Flutter project uses a few private packages and many public ones. pubpkg can serve both from one address: packages it hosts come from its own storage, and every other package is fetched from an upstream repository, which is pub.dev unless changed, and kept.

What this gives a team:

- **One address.** Set `PUB_HOSTED_URL` and no `pubspec.yaml` needs a `hosted:` line.
- **Builds that keep working when pub.dev is slow or away**, for every package the server has served before.
- **Machines without internet access** can install public packages, as long as the server can reach upstream or was filled beforehand.

## Modes

`upstream.mode` decides what happens when a client asks for a package this server does not host.

| Mode | Behaviour |
| --- | --- |
| `proxy` (default) | The server fetches the package from `upstream.url`, keeps a copy and serves it. |
| `off` | The server answers "not found" and never contacts upstream. |
| `redirect` | The server redirects the client to `upstream.url`. The client must reach upstream itself. Not recommended. |

A package hosted on this server always wins. Its name is never looked up upstream, not even for a version it lacks, so a public package cannot replace or add to a private one.

## Using it

On every developer and build machine:

```sh
export PUB_HOSTED_URL=https://pub.example.com
dart pub token add https://pub.example.com
```

Then plain dependencies work for private and public packages alike:

```yaml
dependencies:
  acme_core: ^1.0.0   # hosted on your server
  http: ^1.2.0        # from pub.dev, through your server
```

`pubspec.lock` records your server's address for both. Flutter needs one more variable if machines should also get the Flutter SDK's own downloads from elsewhere (`FLUTTER_STORAGE_BASE_URL`); that is outside pubpkg.

Reading upstream packages follows `auth.read` like everything else: with `private` or `restricted` a token is needed, with `public` it is not. A token limited to some packages (`--packages acme_*`) may still read upstream packages, which are public anyway. The client's token is never sent upstream.

## What is cached, and for how long

| What | Kept | Notes |
| --- | --- | --- |
| A package's list of versions | Until removed | Served for `upstream.cache_ttl` (default `10m`), then upstream is asked whether it changed. |
| Archives | Until removed | Fetched the first time a client downloads that version. A published version never changes, so a copy never goes stale. |
| Security advisories | Until removed | Refreshed with the same `cache_ttl`. `dart pub get` shows them as it does with pub.dev. |
| "No such package" | At most one minute | So a package published upstream a moment ago is found soon. |

A new version published upstream appears after at most `cache_ttl`. An administrator can ask for it at once; see [Managing the cache](#managing-the-cache).

Every archive is checked against the SHA-256 in upstream's list of versions before it is stored or served. One that does not match is discarded and the download fails.

Archives are stored next to your own, under `upstream/` in `storage.path`, and count towards its size. `upstream.max_archive_size` (default `256MiB`) is the largest archive that is fetched.

## When upstream is away

- **Cached packages keep working.** A list of versions that is older than `cache_ttl` is served anyway, and the log says so.
- **Packages that were never fetched fail** with status 502 and a message naming upstream. The `dart` client retries such a failure several times before it gives up, which takes a while.
- After a failure the server does not ask upstream again for 30 seconds, so a build does not wait for a timeout on every package.

## Networks without access to upstream

Set `upstream.offline: true`. The server then never contacts upstream and serves only what is in its cache; anything else is "not found".

Fill the cache with `pubpkg mirror`, run where both upstream and the server's data can be reached. It works on the data directly, like `pubpkg token`, and can run while the server does.

```sh
# Everything an application needs, at the versions it was tested with
pubpkg mirror --lockfile app/pubspec.lock

# By name: the latest stable version, chosen versions, or all of them
pubpkg mirror http path
pubpkg mirror http@1.2.0 http@1.1.2
pubpkg mirror --all-versions http
```

A lock file is the reliable source: it names every package the application needs, including the dependencies of its dependencies. Packages named on the command line are copied **without** their dependencies.

From a lock file, `mirror` takes the hosted packages whose address is the upstream repository or this server's `server.public_url`, checks each archive against the checksum in the lock file, and skips packages that are hosted on this server, come from git, a path or the SDK.

For a server on a separate network, run `mirror` on a connected machine with its own data directory, then carry the database and storage directory across, or run it against a copy of the server's data and copy that back.

A client of an offline server resolves against the versions that were copied. Give it the same `pubspec.lock`, or copy every version it may choose.

## Choosing what may come from upstream

```yaml
upstream:
  deny: ["acme_*"]        # never from upstream
  allow: ["http", "flutter_*", "path"]   # if not empty: only these
```

Patterns use `*` for any run of characters. A package that is refused is "not found", and upstream is not asked about it.

### Keeping private names private

With `proxy`, a name this server does not host is sent to upstream to see whether it exists there. That has two consequences worth a minute of thought:

- **A mistyped or not-yet-published private name is sent to pub.dev**, and if someone has published a package of that name there, it is what the client gets. This is the "dependency confusion" attack.
- **`pubpkg mirror --lockfile`** asks upstream about every package in the lock file that this server does not host.

If your private packages share a prefix, close both with one line:

```yaml
upstream:
  deny: ["acme_*"]
```

Two more settings help:

- `publish.upstream_name_check: true` refuses to create a package here whose name already exists upstream; see [publish-rules.md](publish-rules.md).
- `publish.rules.name_pattern` makes the prefix mandatory for everything published here.

Only the package name is sent upstream, with a `User-Agent` of `pubpkg/<version>`. No token, user, or address of your server is included.

## Managing the cache

Administrators have an **Upstream cache** page under **Admin** in the web interface. It lists the cached packages with the number and size of their archives, and can:

- **Check now**: ask upstream for a package's versions without waiting for `cache_ttl`.
- **Remove**: delete a package's cached versions list, advisories and archives. It is fetched again when next asked for, unless the server is offline.
- **Fetch versions** of a package by name.

The same over the [management API](access-control.md), with a token of the `admin` scope:

```sh
curl -H "Authorization: Bearer $TOKEN" https://pub.example.com/api/v1/upstream/packages
curl -X POST   -H "Authorization: Bearer $TOKEN" https://pub.example.com/api/v1/upstream/packages/http/refresh
curl -X DELETE -H "Authorization: Bearer $TOKEN" https://pub.example.com/api/v1/upstream/packages/http
```

Removals and refreshes are written to the audit log.

## Another upstream

`upstream.url` can name any repository that follows the pub repository specification, such as a mirror of pub.dev. The address is fixed in the configuration; nothing a client sends can change where the server connects.

Archives are downloaded only from the host of `upstream.url`. If your upstream keeps its archives on another host, list it in `upstream.archive_hosts`. Redirects are followed only to those hosts, and never from `https` to `http`.

An upstream that itself needs a token is not supported yet.

## Settings

| Setting | Default | |
| --- | --- | --- |
| `upstream.mode` | `proxy` | `proxy`, `off` or `redirect` |
| `upstream.url` | `https://pub.dev` | The upstream repository |
| `upstream.cache_ttl` | `10m` | How long a list of versions is served before upstream is asked again |
| `upstream.offline` | `false` | Never contact upstream |
| `upstream.allow` | none | If set, only these names come from upstream |
| `upstream.deny` | none | These names never come from upstream |
| `upstream.archive_hosts` | none | Other hosts archives may be downloaded from |
| `upstream.max_archive_size` | `256MiB` | The largest archive fetched |

## Things to know

- **The web pages list only packages hosted here.** Upstream packages are served to the `dart` client but have no page; links for them lead to upstream.
- **Downloads of upstream packages are not counted** in the download statistics.
- **Nothing is removed automatically.** The cache grows until an administrator removes packages.
- **Retractions upstream** reach clients with the next refresh of the list of versions.
