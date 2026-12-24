# Deploying pubpkg

pubpkg is one program with no runtime dependencies. This page covers the usual ways to run it; ready-made files are in [`deploy/`](../deploy).

Whichever way you choose, three things are needed for a real installation:

1. **A place for the data that outlives the process:** a volume or directory for SQLite and the archives, or PostgreSQL and an S3 bucket. See [storage.md](storage.md).
2. **TLS in front,** from a reverse proxy or ingress, and `server.public_url` set to the address people use. See [reverse-proxy.md](reverse-proxy.md).
3. **An administrator:** `pubpkg user create --email you@example.com --role admin --password-stdin`, run where the data is.

Then decide how public packages are handled ([upstream.md](upstream.md)) and how people sign in ([sign-in.md](sign-in.md)), and set up backups ([operations.md](operations.md#backup-and-restore)).

## Sizing

One small machine (1 CPU, 512 MB of memory) serves a team of hundreds with SQLite. Disk is what grows: the sum of your archives, plus the pub.dev packages your builds use if the proxy is on. Start with 20 GB and watch `pubpkg_upstream_cache_bytes`.

## Docker Compose

[`deploy/compose/sqlite`](../deploy/compose/sqlite/compose.yaml) is the single-machine setup: one container, one volume.

```sh
cd deploy/compose/sqlite
docker compose up -d
docker compose exec pubpkg pubpkg user create --email you@example.com --role admin --password-stdin
```

[`deploy/compose/postgres-s3`](../deploy/compose/postgres-s3/compose.yaml) runs pubpkg with PostgreSQL and an S3-compatible server (Versity S3 Gateway). Copy `.env.example` to `.env` and change every password first. It is a starting point: in production, point pubpkg at the database and object storage your organisation already runs.

Both publish the port on `127.0.0.1` only. Put your reverse proxy in front.

The image runs as a non-root user, has no shell, and keeps its data in `/data`.

## systemd

[`deploy/systemd/pubpkg.service`](../deploy/systemd/pubpkg.service) runs the binary as its own user with the data in `/var/lib/pubpkg` and the configuration in `/etc/pubpkg/pubpkg.yaml`. The steps to install it are at the top of the file.

Secrets can go in `/etc/pubpkg/pubpkg.env`, as `PUBPKG_...=value` lines, readable only by root and the service's group.

Commands that manage the server must run as the same user with the same settings:

```sh
sudo -u pubpkg PUBPKG_CONFIG=/etc/pubpkg/pubpkg.yaml \
  PUBPKG_DATABASE_PATH=/var/lib/pubpkg/pubpkg.db PUBPKG_STORAGE_PATH=/var/lib/pubpkg/blobs \
  pubpkg user list
```

## Kubernetes

[`deploy/helm/pubpkg`](../deploy/helm/pubpkg) is a Helm chart.

```sh
helm install pubpkg deploy/helm/pubpkg \
  --set publicURL=https://pub.example.com \
  --set ingress.enabled=true --set ingress.host=pub.example.com
kubectl exec -it deploy/pubpkg -- pubpkg user create --email you@example.com --role admin --password-stdin
```

By default it runs one pod with SQLite and the archives on a persistent volume, which is kept when the chart is uninstalled.

For more than one replica, use PostgreSQL and S3, with the secrets in a Secret you create:

```sh
kubectl create secret generic pubpkg-secrets \
  --from-literal=PUBPKG_DATABASE_URL='postgres://pubpkg:...@db:5432/pubpkg?sslmode=require' \
  --from-literal=PUBPKG_STORAGE_S3_ACCESS_KEY_ID=... \
  --from-literal=PUBPKG_STORAGE_S3_SECRET_ACCESS_KEY=...

helm install pubpkg deploy/helm/pubpkg \
  --set publicURL=https://pub.example.com \
  --set replicaCount=2 \
  --set database.driver=postgres \
  --set storage.driver=s3 --set storage.s3.bucket=pubpkg \
  --set existingSecret=pubpkg-secrets
```

Things to set for your cluster:

- **Upload size.** Ingress controllers limit request bodies, often to 1 MB. Raise it to at least pubpkg's `publish.max_archive_size` (100 MiB by default); for ingress-nginx, the `nginx.ingress.kubernetes.io/proxy-body-size` annotation. A publish over the controller's limit fails in the client with only "Failed to upload the package."
- **`trustedProxies`.** The address range of the ingress controller's pods, so that the audit log and rate limits see the client's address.
- **Metrics.** On by default on port 9090, which the ingress does not route. `metrics.serviceMonitor.enabled=true` adds a ServiceMonitor for the Prometheus Operator.

## Several processes

With PostgreSQL and shared storage, any number of pubpkg processes can run behind a load balancer. No session affinity is needed. Things that are per process: the rate limit, the queue of webhook deliveries, and the short-lived cache of pub.dev listings.

## A binary on its own

```sh
PUBPKG_SERVER_PUBLIC_URL=https://pub.example.com pubpkg serve --config pubpkg.yaml
```

See [quick-start.md](quick-start.md).
