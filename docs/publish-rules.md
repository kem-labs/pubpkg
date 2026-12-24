# Publish rules

Beyond [who may publish](access-control.md), the server can check what is published. Each check that fails refuses the publish, stores nothing, and tells the client why. Refusals are recorded in the audit log.

Checks run in this order: access, the rules below, the upstream name check, the webhook.

## Rules

```yaml
publish:
  rules:
    name_pattern: "acme_[a-z0-9_]+"
    uploader_domains: [example.com]
    forbid_git_dependencies: true
    forbid_path_dependencies: true
    allowed_dependency_hosts: ["https://pub.dev"]
    no_prerelease: [acme_core, "acme_ui_*"]
```

| Setting | Effect |
| --- | --- |
| `name_pattern` | A regular expression that the whole package name must match. Use it to require a prefix. |
| `uploader_domains` | Only users whose address is in one of these domains may publish. |
| `forbid_git_dependencies` | Refuse packages with a dependency on a git repository. |
| `forbid_path_dependencies` | Refuse packages with a dependency on a local path. |
| `allowed_dependency_hosts` | Hosted dependencies may come only from this server and from the repositories listed. |
| `no_prerelease` | These packages, by name or pattern, may not publish pre-release versions such as `1.0.0-beta.1`. |

The dependency rules look at `dependencies`, not at `dev_dependencies`, which are not installed by those who depend on the package.

The rules apply to everyone, administrators included.

## Names that exist on pub.dev

```yaml
publish:
  upstream_name_check: true
```

A new package is refused when a package of the same name exists in the upstream repository (`upstream.url`, pub.dev by default):

```
A package named http already exists on https://pub.dev. This server does not accept a private package of the same name, because a client could be given the wrong one. Choose another name.
```

This guards against dependency confusion: a private package and a public one with the same name, and a client that resolves to the wrong one. Only new names are checked; a package that is already on your server can still be published.

When the upstream repository cannot be reached, new package names are refused until it can. New versions of existing packages are not affected. Leave the setting off on a server with no route to the upstream repository, and use `name_pattern` to require a prefix nobody else uses instead.

## Webhook

For rules that settings cannot express, the server can ask a service of yours about every publish.

```yaml
publish:
  webhook:
    url: https://hooks.example.com/pubpkg
    secret: "..."        # or PUBPKG_PUBLISH_WEBHOOK_SECRET
    timeout: 10s
```

The service receives a `POST` with a JSON body:

```json
{
  "event": "publish",
  "package": "acme_core",
  "version": "1.4.0",
  "uploader": "ada@example.com",
  "new_package": false,
  "archive_sha256": "9f86d0…",
  "archive_size": 48213,
  "pubspec": { "name": "acme_core", "version": "1.4.0", "dependencies": { } },
  "time": "2026-12-23T16:00:00Z"
}
```

It answers:

| Answer | Result |
| --- | --- |
| Any 2xx status | The publish goes ahead, unless the body is `{"allow": false}`. |
| Any 4xx status, or `{"allow": false}` | The publish is refused. A `message` in the JSON body is shown to the person publishing. |
| Anything else, or no answer within `timeout` | The publish is refused with a message that the check could not be made. |

When `secret` is set, the request has an `X-Pubpkg-Signature` header: `sha256=` followed by the HMAC-SHA256 of the body with the secret, in hex. Check it before trusting the request.

The webhook is called before the package is stored, and is not called for a publish that access or the rules above already refused. The package's archive is not sent. A publish that the service allowed can still fail afterwards, for example when another publish of the same version won, so treat the call as a question and not as a notification.
