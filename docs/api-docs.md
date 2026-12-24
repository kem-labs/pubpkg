# API documentation

pubpkg can host the API reference that `dart doc` generates, per version, and link it from the package's page, as pub.dev does.

pubpkg does not generate the documentation itself: that would mean running a Dart SDK, and code from packages, on the server. You generate it where you already build, and upload it.

## Uploading

After publishing a version, in the package's directory:

```sh
dart doc
PUBPKG_TOKEN=... pubpkg docs upload --server https://pub.example.com
```

`pubpkg docs upload` reads the name and version from `pubspec.yaml`, packs `doc/api`, and sends it. It prints the address the documentation is served at. The token must be allowed to publish the package; in a CI job set up for [trusted publishing](trusted-publishing.md), the job's identity token works.

The `pubpkg` binary is the same one that runs the server; this command talks to the server over HTTP and needs no configuration. Uploading again replaces what was there.

Without the binary, the same can be done with `tar` and `curl`:

```sh
tar -czf - -C doc/api . | curl -fsS -X PUT --data-binary @- \
  -H "Authorization: Bearer $PUBPKG_TOKEN" \
  https://pub.example.com/api/packages/acme_ui/versions/1.4.0/documentation
```

To remove it, send `DELETE` to the same address. Deleting a version or a package removes its documentation.

## Reading

- `/documentation/<package>/<version>/` is the documentation of one version.
- `/documentation/<package>/latest/` is that of the latest version.
- The package's page shows an "API reference" link for versions that have documentation.

Reading follows the package's access rules. A person who is not signed in is sent to sign in first.

## Limits

```yaml
docs:
  enabled: true
  max_upload_size: 200MiB   # the archive, compressed
```

One version's documentation may have at most 50,000 files and 512 MiB unpacked. Remember the reverse proxy's own limit on request bodies.

## Security

Generated documentation contains scripts, and whoever may publish a package decides what is uploaded for it. The pages are served from the same address as the web interface, so pubpkg confines them: every response carries a Content Security Policy under which a page of documentation

- may load scripts, styles and data only from its own package's documentation (plus the Google Fonts stylesheets that `dart doc` pages refer to);
- may not call pubpkg's API or read its pages;
- may not open windows, submit forms, or embed other pages, and may not be embedded;
- may not install a service worker or start other workers.

What this does not prevent: a page of documentation runs at the web interface's address, so it can change what the address bar shows to another path of this server and draw whatever it likes there, such as a sign-in form that is not pubpkg's. If the people who may publish are not people you trust that far, set `docs.enabled: false`.

Files of kinds that documentation does not consist of are served as downloads. The archive is checked on upload: only plain files, no links, no paths that leave the directory.

The pages of `dart doc` load fonts from Google. On a network without access to it they fall back to the browser's fonts, and icons may show as words.

If you would rather not host uploaded pages at all, set `docs.enabled: false`.

## Generating on the server

By default pubpkg hosts what is uploaded and generates nothing. It can instead run `dart doc` itself on each version as it is published:

```yaml
docs:
  generate:
    enabled: true
    dart: dart          # the dart program, a name on the PATH or a full path
    flutter: ""         # the flutter program; empty leaves Flutter packages out
    timeout: 10m        # the longest the work on one version may take
```

The server then needs a Dart SDK (the published container image has none; build one on top of it that adds the SDK). The server refuses to start if the program is not found.

How it works:

- Versions are documented one at a time, a moment after they are published. The package page shows the "API reference" link once it is done. The log says `documentation generated`, or why not.
- The tools fetch the package's dependencies from this server, so private dependencies and packages proxied from pub.dev both work. They read as the person who published the version, with a credential that exists only inside the server process and only while that version is worked on. A version that depends on something its uploader may not read is therefore not documented.
- A version that already has documentation is left alone, so an upload always wins. To replace generated documentation, upload your own.
- Versions published before generation was turned on are not documented. Upload for those.
- A package that needs the Flutter SDK is skipped unless `flutter` is set; its `dart` is then used for the documentation.

It is off by default because it runs the Dart tools on whatever people publish. pubpkg narrows what a package can do with that:

- The tools get an environment of their own, with none of the server's settings or secrets in it, and each version gets a package cache of its own, removed when the work is done.
- `dartdoc_options.yaml` is removed before `dart doc` runs, because it can make dartdoc run programs.
- git is disabled, and a version is skipped if it names a dependency from a git repository, a path, or a server other than this one and its upstream.
- The archive is unpacked with the same care as an upload.

This is not a sandbox. The tools run as the server's user and can reach the network. A dependency further down the tree that names another server makes the tools contact it. If the people who may publish are not people you would let run a build on the server, leave generation off and upload from CI, or run pubpkg in a container with nothing else in it.

With several processes, the one that received the publish does the work. With `server.public_url` set, the server must be able to reach its own public address.

## Not available

- Generating documentation for versions that were published earlier.
- Documentation for packages served from pub.dev: follow the link to pub.dev.
