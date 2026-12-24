# Operating pubpkg

## Health

- `GET /healthz` answers 200 while the process runs. Use it for liveness.
- `GET /readyz` answers 200 when the database and blob storage are reachable, and 503 with the failing check otherwise. Use it for readiness and for load balancers.

Neither needs a token, and neither is rate limited.

## Metrics

Metrics are served in the Prometheus format on a listener of their own, so that they are never exposed with the packages:

```yaml
metrics:
  addr: "127.0.0.1:9090"   # empty, the default, turns metrics off
```

Scrape `http://<addr>/metrics`. Do not expose the address publicly: it needs no token.

| Metric | Meaning |
| --- | --- |
| `pubpkg_http_requests_total{method,route,code}` | Requests answered. `route` is a pattern such as `GET /api/packages/{package}`, never a package name. |
| `pubpkg_http_request_duration_seconds{method,route}` | How long answers took. |
| `pubpkg_http_requests_in_flight` | Requests being answered now. |
| `pubpkg_http_rate_limited_total` | Requests refused by the rate limit. |
| `pubpkg_versions_published_total` | Versions published since the process started. |
| `pubpkg_archive_downloads_total{source}` | Archives served; `source` is `hosted` or `upstream`. |
| `pubpkg_webhook_deliveries_total{result}` | Event webhook deliveries: `delivered`, `failed` or `dropped`. |
| `pubpkg_packages` | Packages hosted. |
| `pubpkg_upstream_cache_bytes`, `pubpkg_upstream_cache_archives` | Size of the pub.dev cache. |
| `pubpkg_build_info{version}` | The running version. |

The usual Go and process metrics (`go_*`, `process_*`) are there too. Useful alerts: `/readyz` failing, a rising rate of `code=~"5.."`, and `pubpkg_webhook_deliveries_total{result!="delivered"}` increasing.

## Rate limiting

```yaml
server:
  rate_limit:
    requests_per_minute: 600   # 0, the default, turns it off
    burst: 0                   # 0 means a tenth of the rate, at least 10
```

The limit is per client address. A client over it gets `429 Too Many Requests` with a `Retry-After` header; `dart pub` reports the message. One `dart pub get` makes a request per dependency and one per download, and a CI system may run many at once from one address, so set the limit generously: it is there to stop a runaway script, not to shape normal use.

Behind a reverse proxy, list the proxy in `server.trusted_proxies`. Otherwise every request appears to come from the proxy and all clients share one allowance. See [reverse-proxy.md](reverse-proxy.md).

Each pubpkg process counts for itself: with three processes the effective limit is up to three times the setting.

Password sign-in has its own limit, which is always on: an account is locked for 15 minutes after 10 failed attempts, and a client address after 100. Those counts are kept in the database, so they hold across processes and restarts.

## Backup and restore

What must be backed up: the database and the archives. The configuration file and its secrets are yours to keep.

### SQLite and a directory

```sh
pubpkg backup /backups/pubpkg-$(date +%F).tar
```

The file holds a consistent copy of the database and every archive. It can be made while the server runs. `pubpkg backup -` writes to standard output, to pipe into compression or encryption. The command refuses to write over an existing file.

The file holds password hashes and token hashes. Protect it as you protect the data directory.

To restore, on a machine with the same configuration, with the server stopped:

```sh
pubpkg restore /backups/pubpkg-2026-12-24.tar
```

Restore never overwrites: the database file must not exist and storage must be empty. Afterwards it checks that every listed version has its archive and warns about any that do not. A backup from an older pubpkg is upgraded when restored.

Test a restore before you need one.

### PostgreSQL and S3

Use the tools made for them. They are better at it than pubpkg could be.

- **PostgreSQL:** `pg_dump`, or your provider's snapshots and point-in-time recovery.
- **S3:** bucket versioning and replication.

Back up the database **before** the bucket, or take the bucket's state from a later moment than the database's. An archive without a database record is harmless; a record without its archive is a version that cannot be downloaded.

Mixed setups are covered by flags: `pubpkg backup --storage-only` copies only the archives (from a directory or a bucket), and `--database-only` only a SQLite database.

## Capacity

A measurement, to give a sense of scale. `tools/loadtest` publishes packages and then reads the way many `dart pub get` runs would: four version listings for every download, each request authenticated with a token.

On one laptop (Apple M4 Max), with the default SQLite and directory storage, and the load generator on the same machine:

| | Result |
| --- | --- |
| Publishing 1,000 versions of 200 packages, 8 at a time | 268 versions per second; median 22 ms, 99% under 160 ms |
| Reading with 64 clients for 20 seconds | 6,060 requests per second, none failed |
| Version listing | median 6 ms, 99% under 42 ms |
| Archive download (small archives) | median 5 ms, 99% under 38 ms |
| Server memory afterwards | 70 MiB |

One `dart pub get` of a project with 100 dependencies makes about 200 requests, so this is far more than a team produces. Real limits come sooner from disk and network when archives are large. PostgreSQL and S3 were not measured.

To measure your own installation, against a server made for the purpose (it publishes packages named `load_NNNN`):

```sh
PUBPKG_TOKEN=... go run ./tools/loadtest --server http://127.0.0.1:4000
```

## Upgrading

See [upgrading.md](upgrading.md) for the full procedure and what is promised between versions.


Replace the binary or image and restart. The database is upgraded at startup. Back up first: downgrading to an older version is not supported once a newer one has run.

With PostgreSQL and S3 and several processes, upgrade them one at a time for no downtime.

## Logs and the audit log

The server logs to standard output, one JSON object per line by default. Every request has a `request_id`, which is also in the `X-Request-Id` response header and in error messages people may send you.

Who did what (publishing, tokens, access changes, retractions, deletions) is recorded in the audit log, in the database: see the Audit log page under Admin, or `GET /api/v1/audit` ([access-control.md](access-control.md#audit-log)).
