# pubpkg and the alternatives

Questions that come up when choosing how to host private Dart and Flutter packages. This page tries to be fair; corrections are welcome.

## unpub

[unpub](https://github.com/pd4d10/unpub) is the project pubpkg set out to replace: a Dart server with MongoDB, a web interface, and Google sign-in. It has not had a code change since November 2022, and its published release no longer compiles with a current Dart SDK.

| | unpub | pubpkg |
| --- | --- | --- |
| Runs as | Dart program; needs a Dart SDK and MongoDB | one binary or container; nothing else needed |
| Database | MongoDB | SQLite, or PostgreSQL |
| Archives | a directory; S3 and others by writing Dart code | a directory, or S3-compatible storage by configuration |
| Who can publish | whoever has a Google account token; uploaders per package | tokens with scopes; users, groups, per-package and name-pattern access |
| Who can read | everyone who reaches the server | public, anyone with a token, or per package |
| Sign-in | Google accounts | passwords, or any OpenID Connect provider |
| Tokens for CI | a Google refresh token copied from a developer's machine | `pubpkg token create`, with scope, package pattern and expiry |
| pub.dev packages | redirects the client to pub.dev | serves and caches them; works offline; one URL in `pubspec.lock` |
| Behind a proxy, under a path | breaks in several ways | supported and tested with nginx |
| Retract, discontinue, delete | no | yes |
| Audit log, metrics, webhooks | no | yes |
| Upload size limit, archive checks | none | configurable limit; archives are inspected before they are accepted |

[PLAN.md](PLAN.md) maps each of unpub's open issues and pull requests to what pubpkg does about it.

There is no tool that imports an unpub installation. Publish your packages to pubpkg again; a script over your packages and their git tags does it.

## pub_server

*([unpub issue #40](https://github.com/pd4d10/unpub/issues/40) asked how unpub differs from it.)*

[pub_server](https://github.com/dart-archive/pub_server) was a Dart *library* from the Dart team for writing a server that speaks the pub protocol: you supplied the storage and the program around it. It came with an example, not a product: no users, no web interface, no access control. It is archived and implements the older version of the protocol.

pubpkg is a complete server that you configure instead of program, and implements the current protocol (version 2 of the hosted repository specification).

## Self-hosting pub.dev's own code

*([unpub issue #8](https://github.com/pd4d10/unpub/issues/8) asked about forking it.)*

[pub-dev](https://github.com/dart-lang/pub-dev) is the source of pub.dev. It is built for one installation: it depends on Google Cloud services (Datastore, Cloud Storage, App Engine), runs package analysis and documentation generation across many machines, and its maintainers do not support running it elsewhere. Running a private copy means operating a large system and following its changes yourself.

pubpkg borrows pub.dev's page layout so that it feels familiar, and none of its code. It does not compute pub points or generate API documentation.

## A git or path dependency

Dart can depend on a package straight from a git repository. For a few packages that is the simplest answer, and needs no server.

It stops working well when packages depend on each other: git dependencies have no version solving, so every consumer pins a ref, and two packages that need different refs of a third cannot be reconciled. `dart pub publish`, version constraints, and `dart pub outdated` only work with a repository.

## A general artifact repository

Products such as JFrog Artifactory and Cloudsmith host pub packages beside many other formats. If your organisation already runs one, use it: one less system.

pubpkg is for teams that want something small, free and open source that does this one thing, with a pub.dev-like interface for browsing packages.

## When not to use pubpkg

- Your packages can be public: publish them to pub.dev.
- You have two or three internal packages that rarely change: git dependencies are enough.
- You need pub points, generated API documentation or publisher verification: pubpkg does not have them.
