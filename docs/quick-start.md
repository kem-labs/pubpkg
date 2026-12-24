# Quick start

This takes a new server from nothing to a published package that another project installs. It needs the `pubpkg` binary and the Dart or Flutter SDK on your own machine. The server itself needs neither Dart nor a database.

## 1. Start the server

```sh
make build        # needs Go 1.26 or later; produces ./pubpkg
./pubpkg serve
```

The server listens on port 4000 and keeps everything in `./data`: a SQLite database and the package archives. Back up that directory to back up the server.

If people will reach the server by any address other than the one it listens on, tell it that address now. It is used in every URL the server hands to clients.

```sh
PUBPKG_SERVER_PUBLIC_URL=https://pub.example.com ./pubpkg serve
```

See [reverse-proxy.md](reverse-proxy.md) for TLS, proxies and serving under a path. The examples below use `http://localhost:4000`.

## 2. Create your account and a token

Nobody can read or publish until a user and a token exist. Run these on the machine where the server's data lives. They are safe while the server is running.

```sh
./pubpkg user create --email you@example.com --role admin --password-stdin
./pubpkg token create --name laptop --owner you@example.com --scope publish
```

The first command reads a password from standard input: type it and press Enter. It makes you an administrator, who may do everything. With the password you can also sign in at the server's address in a browser and create tokens there.

The token is printed once and cannot be shown again. Only a hash of it is stored.

- `--scope publish` allows publishing and reading.
- `--scope read` (the default) allows reading only. Use it for people and build machines that only install packages.
- `--expires 90d` makes the token stop working after that time.
- `--packages 'acme_*'` limits the token to packages matching that name or pattern.
- `--owner` is the user the token belongs to, recorded as the uploader of whatever it publishes. If nobody has that address yet, a user without a password is created, which is how to make a token for a build server.

`pubpkg token list` shows tokens and when each was last used. `pubpkg token revoke ID` stops one working immediately.

## 3. Give the token to the Dart client

```sh
dart pub token add http://localhost:4000
```

Paste the token when asked. Flutter uses the same store, so `flutter pub` is covered too.

## 4. Publish a package

In the package's `pubspec.yaml`:

```yaml
publish_to: http://localhost:4000
```

Then:

```sh
dart pub publish
```

You now own `my_package`: other people need to be [given access](access-control.md) before they can publish new versions of it.

## 5. Use the package

In another project's `pubspec.yaml`:

```yaml
dependencies:
  my_package:
    hosted: http://localhost:4000
    version: ^1.0.0
```

Then `dart pub get` or `flutter pub get`.

To get every package through the server instead, public ones included, set `PUB_HOSTED_URL=http://localhost:4000` and drop the `hosted:` line. The server fetches packages it does not host from pub.dev and keeps a copy; see [upstream.md](upstream.md). Set `upstream.mode: off` if the server must never contact pub.dev.

## 6. Look at it in a browser

Open <http://localhost:4000> and sign in with the address and password from step 2. The package you published is on the start page, with its README, versions and the lines to install it. As an administrator you also have the **Admin** pages for users, groups and access.

## Next

- [access-control.md](access-control.md): users, groups and who may read and publish what.
- [sign-in.md](sign-in.md): passwords, and signing in through your identity provider.
- [web-interface.md](web-interface.md): the pages, search and badges, and [customizing.md](customizing.md) for your own name, logo and colours.
- [publishing.md](publishing.md): what the server accepts and the errors it reports.
- [publish-rules.md](publish-rules.md): name rules, the pub.dev name check and the webhook.
- [using-packages.md](using-packages.md): tokens on build machines, mixing private and public packages.
- [upstream.md](upstream.md): the pub.dev proxy and cache, offline servers and `pubpkg mirror`.
- [reverse-proxy.md](reverse-proxy.md): running behind nginx, Caddy or a load balancer.
- [`pubpkg.example.yaml`](../pubpkg.example.yaml): every setting.
