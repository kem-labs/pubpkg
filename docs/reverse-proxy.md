# Running behind a reverse proxy

pubpkg speaks plain HTTP. For TLS, put it behind a reverse proxy or load balancer.

The server puts absolute URLs in its responses: where to upload, where to download each archive, and the URL in the "add a token" message. They must be the address clients use, not the address the server listens on. There are two ways to tell it.

## Option 1: set the public URL (recommended)

```yaml
server:
  public_url: https://pub.example.com
```

or `PUBPKG_SERVER_PUBLIC_URL=https://pub.example.com`.

Every generated URL is built on this value and request headers are ignored for the purpose. It works with any proxy and needs nothing from it.

## Option 2: trust the proxy's headers

Leave `public_url` unset and list the proxy's address:

```yaml
server:
  trusted_proxies: ["10.0.0.0/8"]
```

For requests that arrive from a listed address, the server reads the original scheme, host, port and path prefix from `Forwarded`, or from `X-Forwarded-Proto`, `X-Forwarded-Host`, `X-Forwarded-Port` and `X-Forwarded-Prefix`. Use this when one server is reached under several names.

Headers from any other address are ignored, so a client cannot make the server hand out URLs of its choosing. List only addresses you control.

## Upload size

Proxies limit request bodies, often to 1 MB. A publish that exceeds the proxy's limit fails in the client with only `Failed to upload the package.`, because the request never reaches pubpkg. Raise the proxy's limit to at least `publish.max_archive_size` (100 MiB by default).

## nginx

```nginx
server {
    listen 443 ssl;
    server_name pub.example.com;
    # ssl_certificate ...; ssl_certificate_key ...;

    client_max_body_size 100m;

    location / {
        proxy_pass http://127.0.0.1:4000;
        proxy_set_header Host $host;
        proxy_request_buffering off;
    }
}
```

With `server.public_url: https://pub.example.com`.

`proxy_request_buffering off` streams uploads to pubpkg instead of writing them to nginx's disk first.

To use forwarding headers instead of `server.public_url`, set `server.trusted_proxies: ["127.0.0.1"]` and have nginx send them:

```nginx
location / {
    proxy_pass http://127.0.0.1:4000;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-Host $http_host;
}
```

## Caddy

```
pub.example.com {
    reverse_proxy 127.0.0.1:4000
}
```

With `server.public_url: https://pub.example.com`.

## Serving under a path

To serve at `https://example.com/tools/pub`, set:

```yaml
server:
  public_url: https://example.com/tools/pub
```

The proxy may pass the path through unchanged or strip the prefix; pubpkg accepts both.

```nginx
location /tools/pub/ {
    proxy_pass http://127.0.0.1:4000;   # no path after the port: passed unchanged
    proxy_set_header Host $host;
    client_max_body_size 100m;
    proxy_request_buffering off;
}
```

If nginx strips the prefix and you rely on forwarding headers, it must also send the prefix:

```nginx
location /tools/pub/ {
    proxy_pass http://127.0.0.1:4000/;  # the trailing slash strips /tools/pub
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-Host $http_host;
    proxy_set_header X-Forwarded-Prefix /tools/pub;
    client_max_body_size 100m;
}
```

Clients then use the full URL everywhere:

```sh
dart pub token add https://example.com/tools/pub
```

```yaml
publish_to: https://example.com/tools/pub
```

## Health checks

| Endpoint | Meaning |
| --- | --- |
| `GET /healthz` | The process is running. Use for liveness. |
| `GET /readyz` | The database and storage are usable. Use for readiness and load-balancer checks. |

Neither needs a token.

## Plain HTTP

The Dart client stores tokens only for `https://` URLs, with an exception for `localhost` and loopback addresses. For any other address `dart pub token add` answers "url must be https://, insecure repositories cannot use authentication", so serve HTTPS.

## The client's address

pubpkg records the client's address in the audit log and counts requests per address for the [rate limit](operations.md#rate-limiting) and for failed sign-ins. Behind a proxy, every connection comes from the proxy.

List the proxy in `server.trusted_proxies` and have it send `X-Forwarded-For` (the nginx configurations above do). pubpkg then uses the last address in that header that is not itself a trusted proxy. Addresses further left are ignored, since a client can write anything there.

Without `trusted_proxies` the header is ignored and the proxy's address is used. That is safe, but with a rate limit on, all clients then share one allowance.

