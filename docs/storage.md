# Database and storage

pubpkg keeps two kinds of data: **metadata** (packages, versions, users, tokens, the audit log) in a database, and **archives** (the `.tar.gz` of each version) in blob storage. Each has two choices.

| | Simple | For several processes |
| --- | --- | --- |
| Metadata | SQLite, one file | PostgreSQL |
| Archives | a directory | an S3-compatible bucket |

Start with SQLite and a directory. They need nothing else, are fast, and one machine serves a large team. Move to PostgreSQL and S3 when you want more than one pubpkg process (for availability, or zero-downtime upgrades), or when your organisation already runs and backs up those services.

The two choices are independent: SQLite with S3, or PostgreSQL with a directory on shared storage, both work. More than one process needs PostgreSQL *and* storage that every process sees.

## SQLite

```yaml
database:
  driver: sqlite
  path: data/pubpkg.db
```

The file must be on a local disk, not on NFS or another network filesystem. Only one pubpkg server may use it. The command line (`pubpkg user`, `pubpkg token`, ...) can be used while the server runs.

## PostgreSQL

```yaml
database:
  driver: postgres
  max_open_conns: 20
```

```sh
export PUBPKG_DATABASE_URL='postgres://pubpkg:secret@db.internal:5432/pubpkg?sslmode=require'
```

Give the connection string through the environment, so that the password is not in a file. pubpkg needs a database it owns, on a PostgreSQL version that is still supported upstream. It is tested with PostgreSQL 17. It creates and upgrades its tables at startup; when several processes start together, one does the work and the others wait.

Every write takes one lock, so writes happen one at a time across all processes. Publishing is rare compared to reading, and reads are not affected. `max_open_conns` is per process: keep the total under the database's `max_connections`.

There is no tool to move an existing SQLite database into PostgreSQL. Decide before you have data you care about, or publish the packages again.

## A directory

```yaml
storage:
  driver: fs
  path: data/blobs
```

## An S3-compatible bucket

Amazon S3, MinIO, Ceph, Cloudflare R2, Google Cloud Storage in its S3 mode, and others. It is tested with MinIO and with Versity S3 Gateway.

```yaml
storage:
  driver: s3
  s3:
    endpoint: http://minio.internal:9000   # empty for Amazon S3
    region: us-east-1
    bucket: pubpkg
    prefix: ""            # to share a bucket
    path_style: true      # MinIO and most self-hosted stores
```

```sh
export PUBPKG_STORAGE_S3_ACCESS_KEY_ID=...
export PUBPKG_STORAGE_S3_SECRET_ACCESS_KEY=...
```

Leave both keys empty to use the environment's credentials, as the AWS tools do: `AWS_ACCESS_KEY_ID`, `~/.aws/credentials`, or the role of the instance or pod.

The bucket must exist; pubpkg does not create it. It needs to get, put, delete and list objects under its prefix. The bucket must be private: pubpkg decides who may read a package.

`/readyz` reports `"storage": "fail"` when the bucket cannot be reached, and the server logs the reason at startup.

### Signed URLs

By default archives pass through pubpkg. With signed URLs, pubpkg checks that the client may read the package and then redirects it to the bucket, with a URL that works for a short time:

```yaml
storage:
  s3:
    signed_urls: true
    signed_url_ttl: 15m
    public_endpoint: https://s3.example.com   # where clients reach the bucket, if not `endpoint`
```

This takes download traffic off pubpkg. Consider what it needs:

- **Clients must reach the bucket.** Developers' machines and CI need a route to the storage service, not just to pubpkg.
- **The URL is the permission.** Anyone who gets it can download that one archive until it expires. It is not logged by pubpkg, and the client does not send its pubpkg token to the storage service.
- **Packages from pub.dev are not redirected.** Cached upstream archives are still served by pubpkg.

`dart pub` and `flutter pub` follow the redirect. If the storage service cannot sign a URL, pubpkg serves the archive itself.
