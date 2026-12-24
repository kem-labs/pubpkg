# The web interface

pubpkg serves a website at the same address as the package repository. Its start page, package list and package pages follow the layout of [pub.dev](https://pub.dev), so they should feel familiar. Everything is served by the pubpkg binary itself: no page loads a font, script or stylesheet from another site, so the interface works on a network without internet access.

Who can see what follows the server's [read mode](access-control.md):

| `auth.read` | Without signing in | Signed in |
| --- | --- | --- |
| `public` | Every package | Every package |
| `private` (default) | The sign-in page only | Every package |
| `restricted` | The sign-in page only | The packages the person was given access to |

A package a person may not read looks exactly like a package that does not exist: it is missing from lists, searches and counts, and its page is the same "not found" page.

## Pages

- **Start page** (`/`): the search box, the most recently updated packages and the most downloaded ones.
- **Package list** (`/packages`): search results, ten to a page, with filters for platform and SDK and a choice of ordering.
- **Package page** (`/packages/<name>`): tabs for the README, changelog, example, installing and versions; beside them the description, links, topics, license, dependencies and a chart of weekly downloads. `/packages/<name>/versions/<version>` shows the same for an older version.
- **Account** (`/account`): a person's own tokens and password. See [Signing in](sign-in.md).
- **Admin** (`/admin`): users, groups, access and the audit log, for administrators.
- **Help** (`/help`): how to set up the `dart` tool for this server, and the search syntax.

## Search

Every word typed must be found in a package's name, its description or the README of its latest version. A word matches from its start, so `auth` finds `authentication`; a name also matches anywhere, so `parser` finds `http_parser`. A package whose name is exactly what was typed comes first, then names that start with it.

Words of the form `kind:value` narrow the search:

| Filter | Finds packages that |
| --- | --- |
| `sdk:dart`, `sdk:flutter` | work with that SDK |
| `platform:android`, `ios`, `linux`, `macos`, `web`, `windows` | support that platform |
| `topic:<name>` | list that topic in `pubspec.yaml` |
| `dependency:<package>` | depend on that package |
| `license:<id>` | have that license, for example `license:mit` |
| `uploader:<email>` | that person published a version of (signed-in users only) |
| `is:plugin` | are Flutter plugins |

Results can be ordered by relevance, most recently updated, newest package or most downloads in the past 30 days.

### Where the SDK and platform labels come from

pub.dev works these out by analysing each package with the Dart SDK. pubpkg has no Dart SDK, so it reads them from the package itself:

1. A `platforms:` section in `pubspec.yaml` is taken as written.
2. A Flutter plugin supports the platforms it declares under `flutter: plugin: platforms:`.
3. Any other Flutter package is labelled with every platform.
4. A Dart package is labelled with every platform, minus the web if its `lib/` imports a native-only library such as `dart:io`, or minus everything but the web if it imports a web-only one such as `dart:js_interop`. A package that imports both is assumed to choose with conditional imports.

If the labels are wrong for a package, add a `platforms:` section to its `pubspec.yaml`.

The license name is recognised from the text of the `LICENSE` file. A text that is not recognised is shown as `custom`.

## The package page

- **README and changelog** are rendered from Markdown, with GitHub's extensions (tables, task lists, strikethrough) and syntax highlighting. HTML in them is filtered: scripts, styles and forms are removed. Relative links and images are resolved against the `repository` in `pubspec.yaml` when that is on GitHub, GitLab or Bitbucket.
- **Example** shows the package's example: `example/example.md` or `example/README.md` if there is one, otherwise `example/main.dart`, `example/lib/main.dart`, `example/bin/main.dart`, a file named `*_example.dart`, or failing those another Dart file directly in `example/` or `example/lib/`.
- **Installing** gives the command and the `pubspec.yaml` lines for this server, with its address filled in.
- **Versions** lists every version with its minimum Dart SDK, when it was published and a download link. A signed-in browser can download archives directly.
- **Admin** appears for people who administer the package: it lists who has access and lets them give or remove it. Access given by a name pattern is managed by the server's administrators.

In place of pub.dev's likes and points, which need pub.dev's own analysis and community, the score box shows the number of versions and the downloads in the past 30 days.

Who published a package is shown to signed-in users only.

### The Admin tab

People who administer a package see an Admin tab: who has access, retracting and restoring versions, and marking the package discontinued. Server administrators also see the controls for deleting a version or the package, which ask you to type its name to confirm. What each of these means for people who use the package is in [managing-packages.md](managing-packages.md).

## Download counts

Each complete download of an archive is counted, by day and version, whether by `dart pub get`, a build server or a browser. Counts are kept in memory and written every ten seconds and at shutdown, so a download appears on the pages a few seconds later, and a crash can lose the last few seconds of counts. No address, user or token is recorded with a count.

Packages that come from the upstream repository are not counted, and have no page here.

## Badges

A README can show a package's latest version and monthly downloads:

```markdown
[![version](https://pub.example.com/badge/v/my_package)](https://pub.example.com/packages/my_package)
[![downloads](https://pub.example.com/badge/d/my_package)](https://pub.example.com/packages/my_package)
```

The images are drawn by pubpkg itself. A badge follows the same access rules as the package page, so the badge of a private package only appears for a browser that is signed in to pubpkg; in a README on another site it will be a broken image unless the server is `public`.

## Images in READMEs

README images are loaded by the reader's browser from wherever the README points, as on pub.dev. On a network without internet access, images hosted elsewhere will not appear; the rest of the page is unaffected.

## After an upgrade

The search index, the labels and the example and license of each version are built when a version is published. When pubpkg starts, it brings them up to date in the background for anything published by an earlier release, reading those archives once. The server answers requests meanwhile; on a large repository the package list fills in over the first minutes.

## Changing how it looks

See [Customizing the web interface](customizing.md).
