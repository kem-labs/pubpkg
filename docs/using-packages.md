# Using packages

There are two ways to point a project at the server. Both work with unmodified `dart pub` and `flutter pub`.

## Setting up a machine

The quickest way to give the Dart client a token, if you have the `pubpkg` binary:

```sh
pubpkg login --server https://pub.example.com
```

It prints a short code and opens the server in your browser. You sign in there, check that the page shows the same code, choose whether the token may publish or only read, and approve. The command then receives a token and stores it with `dart pub token add` (or `flutter`, if there is no `dart`). The token is never shown; it appears on your account page as "pubpkg login from ..." and can be revoked there. It expires after 90 days, or sooner if the server limits token lifetimes.

Approve a code only if you started the command yourself. Someone who sends you a link to approve is asking for a token that acts as you.

On a machine without a browser, use `--no-browser` and open the address it prints on another device. In a script, pipe in a token you already have: `pubpkg login --server ... --token-stdin`.

Without the binary, create a token on the account page and run `dart pub token add https://pub.example.com` yourself; the result is the same.

## One address for everything

Make the server the default source on each machine:

```sh
export PUB_HOSTED_URL=https://pub.example.com
```

```yaml
dependencies:
  my_package: ^1.0.0   # hosted on your server
  http: ^1.2.0         # from pub.dev, through your server
```

With the default `upstream.mode: proxy`, the server fetches public packages from pub.dev, keeps a copy and serves them, so builds keep working when pub.dev is away. See [upstream.md](upstream.md) for the cache, offline use and how to keep private names from being looked up on pub.dev.

## Naming the server per dependency

Without `PUB_HOSTED_URL`, name the server for each private dependency:

```yaml
dependencies:
  my_package:
    hosted: https://pub.example.com
    version: ^1.0.0
```

Everything else in `pubspec.yaml` keeps coming from pub.dev directly. This is the most explicit setup: a public package can never be mistaken for a private one or the other way round. With it you can set `upstream.mode: off`, and the server never contacts pub.dev.

## Tokens

With the default setting, `auth.read: private`, every request needs a token. Add one once per machine:

```sh
dart pub token add https://pub.example.com
```

A token with the `read` scope is enough to install packages. Without one, the client says:

```
https://pub.example.com package repository requested authentication!
You can provide credentials using:
    dart pub token add https://pub.example.com
```

On build machines, keep the token in a secret:

```sh
dart pub token add https://pub.example.com --env-var PUBPKG_TOKEN
flutter pub get
```

To let anyone who can reach the server install packages without a token, set `auth.read: public`. Publishing still needs a token.

## Packages that are not on this server

`upstream.mode` decides what happens when a client asks this server for a package it does not host.

| Mode | Behaviour |
| --- | --- |
| `proxy` (default) | The server fetches the package from `upstream.url`, which is pub.dev unless changed, keeps a copy and serves it. |
| `off` | The server answers "not found". Right for the per-dependency setup. |
| `redirect` | The server redirects the client to `upstream.url`. Clients must reach it themselves. Not recommended. |

In every mode, a package name that exists on your server is always answered by your server, even for a version you have not published, and upstream is consulted only after the access check, so a client without a valid token gets nothing from it either.

[upstream.md](upstream.md) has the details.

## Checksums

The server reports the SHA-256 of every archive, and the client records it in `pubspec.lock` and verifies it on download. Because a published version never changes, a lock file stays valid for as long as the version exists.

## Melos

[Melos](https://melos.invertase.dev) works without extra setup. It reads each package's `publish_to` and the token you added with `dart pub token add`, so `melos list --no-published` and `melos publish` compare against and publish to your server.

```sh
melos publish --no-dry-run --yes
```

## Older tools

The server also answers the older endpoints some tools still use:

- `GET /api/packages/<package>/versions/<version>`
- `GET /packages/<package>.json`

## Troubleshooting

| Symptom | Cause |
| --- | --- |
| The client asks for a token although one was added | The URL in `pubspec.yaml` differs from the one given to `dart pub token add`. They must match exactly, including scheme, port and path. |
| Archive downloads go to the wrong host or to `http://` | The server does not know its public address. Set `server.public_url`; see [reverse-proxy.md](reverse-proxy.md). |
| A public package is reported as not found | `upstream.mode` is `off`, the server is `offline` and has no copy, or `upstream.allow` and `upstream.deny` exclude the name. See [upstream.md](upstream.md). |
| `dart pub get` retries for a long time, then fails on a public package | The server could not reach upstream and has no copy of that package. The message names the package. |
