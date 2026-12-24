# Webhooks

pubpkg can tell other systems when something happens to a package: post to a chat channel, start a build, update a catalogue.

These webhooks are told *after* the fact. To decide whether a publish is allowed, use the validation webhook in [publish-rules.md](publish-rules.md) instead.

## Configuration

Webhooks are set in the configuration file (there are no environment variables for them, since there can be several):

```yaml
webhooks:
  - url: https://hooks.example.com/pubpkg
    secret: "a long random string"
    events: [package.published]   # empty or absent: every event
    timeout: 10s
```

## Events

| Event | When | `details` |
| --- | --- | --- |
| `package.published` | A version was published. | `new_package`, `archive_sha256`, `archive_size` |
| `version.retracted` | A version was retracted. | |
| `version.restored` | A retraction was taken back. | |
| `package.discontinued` | A package was marked discontinued. | `replaced_by`, if one was named |
| `package.restored` | That mark was removed. | |
| `version.deleted` | A version was deleted. | `archive_sha256` |
| `package.deleted` | A package was deleted, or its last version was. | `versions` |

Changes made with the command line on the server are reported too, with `"actor": "cli"`.

## The request

A `POST` with a JSON body:

```json
{
  "id": "0d9f5c1e7a3b4c2d8e6f1a2b",
  "event": "package.published",
  "time": "2026-12-24T12:00:00Z",
  "actor": "ada@example.com",
  "package": "acme_ui",
  "version": "1.4.0",
  "url": "https://pub.example.com/packages/acme_ui",
  "details": {
    "new_package": false,
    "archive_sha256": "3a6484f4...",
    "archive_size": 48213
  }
}
```

`version` is absent for events about a whole package, and `url` when `server.public_url` is not set.

Headers:

| Header | Value |
| --- | --- |
| `X-Pubpkg-Event` | The event, such as `package.published`. |
| `X-Pubpkg-Delivery` | The event's `id`. The same on every attempt. |
| `X-Pubpkg-Signature` | `sha256=` and the HMAC-SHA256 of the body with the webhook's secret, in hex. Absent without a secret. |

Answer with any 2xx status within the timeout. The body of the answer is ignored.

## Verifying the signature

Compute the HMAC of the raw body, before parsing it, and compare in constant time:

```python
import hashlib, hmac

def verified(secret: bytes, body: bytes, header: str) -> bool:
    expected = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, header)
```

Without a secret anyone who can reach your receiver can send it events. Set one.

## Delivery

- Events go to each webhook in the order they happened.
- A delivery that fails with a network error, a 5xx status, 408 or 429 is tried again after 1, 5 and 30 seconds, then given up and logged. Other statuses are not retried.
- Redirects are not followed.
- A delivery may arrive more than once. Use `id` to recognise a repeat.
- Deliveries wait in memory. When the server stops it takes up to ten seconds to send what is waiting; anything left, and anything waiting when the process is killed, is lost and logged. Do not build something that must never miss an event on webhooks alone: reconcile against the API from time to time.
- A slow or failing receiver does not slow down publishing or other webhooks.

`pubpkg_webhook_deliveries_total` in the [metrics](operations.md#metrics) counts the outcomes.
