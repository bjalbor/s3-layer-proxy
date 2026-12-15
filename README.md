# S3 Layer Proxy

[![CI](https://github.com/bjalbor/s3-layer-proxy/actions/workflows/ci.yml/badge.svg)](https://github.com/bjalbor/s3-layer-proxy/actions/workflows/ci.yml)

An S3-compatible endpoint that puts a local, writable layer in front of an existing S3 storage (the "source").

- **Reads** are served from the local layer if the object is there, otherwise streamed from the source.
- **Writes, overwrites, deletes, copies and multipart uploads** happen exclusively in the local layer.
- **Nothing is ever written to the source.**

Typical use: an application (e.g. Nextcloud) works with a production data set but must not change it – test, training or migration environments.

## How it works

```
client ──SigV4──▶ S3 Layer Proxy ──┬──▶ local layer (files + index)   read/write
                                   └──▶ source (S3)                    GET/HEAD only
```

| Situation | Behaviour |
|---|---|
| Object exists only in the source | served from the source |
| Object exists nowhere | `NoSuchKey` |
| Object written (new or overwriting a source object) | stored in the layer, hides the source version |
| Source object deleted | tombstone in the layer, the object is invisible afterwards |
| Listing | merged view of source and layer |

Protection of the source:
- The source client only offers read methods.
- The HTTP transport to the source lets only `GET` and `HEAD` through.
- The integration tests verify after every run via checksums that the source is unchanged.

Still, use source credentials **with read permissions only**.

### Supported S3 operations

- **Objects:** GetObject, HeadObject (incl. range, `partNumber`, conditional headers, checksums), PutObject (incl. conditional PUT, Content-MD5, `x-amz-checksum-*`, aws-chunked), DeleteObject, DeleteObjects, CopyObject
- **Listing:** ListObjectsV2, ListObjects (v1)
- **Multipart:** Create, UploadPart, UploadPartCopy, ListParts, ListMultipartUploads, Abort, Complete
- **Buckets:** ListBuckets, HeadBucket (buckets are taken 1:1 from the source)

Not supported (`NotImplemented`):
- creating and deleting buckets
- versioning
- writing ACLs, policies, lifecycle rules and tags

`GetObjectTagging` returns an empty tag set. Presigned URLs (signature in the query string) are untested.

## Image

Images are published to the GitHub Container Registry:

| Tag | Content |
|---|---|
| `ghcr.io/bjalbor/s3-layer-proxy:latest` | latest release |
| `ghcr.io/bjalbor/s3-layer-proxy:<x.y.z>` | release |
| `ghcr.io/bjalbor/s3-layer-proxy:<x.y.z>-rc.<n>` | release candidate |
| `ghcr.io/bjalbor/s3-layer-proxy:develop` | current development state |

The image runs as non-root user (`nonroot`, UID 65532), listens on port 7070 (plain HTTP, no TLS) and keeps its data under `/data`.

## Configuration

Configuration is done exclusively via environment variables.

| Variable | Meaning | Default |
|---|---|---|
| `S3LP_ACCESS_KEY`, `S3LP_SECRET_KEY` | credentials clients sign with (SigV4) | **required** |
| `S3LP_SOURCE_ENDPOINT` | URL of the source, e.g. `https://s3.example.com` | **required** |
| `S3LP_SOURCE_ACCESS_KEY`, `S3LP_SOURCE_SECRET_KEY` | credentials for the source (read access is sufficient) | **required** |
| `S3LP_SOURCE_REGION` | region used to sign requests to the source | `us-east-1` |
| `S3LP_SOURCE_PATH_STYLE` | path-style addressing of the source (`false` for virtual-hosted, e.g. AWS) | `true` |
| `S3LP_LISTEN` | address of the S3 endpoint | `:7070` |
| `S3LP_REGION` | region clients must sign with | `us-east-1` |
| `S3LP_DATA_DIR` | directory of the local layer | `/data` |
| `S3LP_MULTIPART_MAX_AGE` | incomplete multipart uploads are removed after this (`0` = never) | `168h` |
| `S3LP_BUCKET_CACHE_TTL` | how long the existence of a source bucket is cached | `30s` |
| `S3LP_ACCESS_LOG` | access log in AWS format: `stdout`, `stderr` or a file path (empty = off) | empty |
| `S3LP_LOG_LEVEL` | `info` or `debug` (request details, secrets masked) | `info` |

The health check `GET /_health` is reachable without authentication. The image is based on distroless, so a shell-based healthcheck is not possible.

For a source with a private CA, mount the CA file and point `SSL_CERT_FILE` to it.

The proxy itself speaks plain HTTP only. If TLS is needed, put a reverse proxy in front of it or run the client in the same Docker network.

## Running with Docker

```bash
docker run -d --name s3-layer-proxy -p 7070:7070 \
  -e S3LP_ACCESS_KEY=... -e S3LP_SECRET_KEY=... \
  -e S3LP_SOURCE_ENDPOINT=https://s3.example.com \
  -e S3LP_SOURCE_ACCESS_KEY=... -e S3LP_SOURCE_SECRET_KEY=... \
  -v s3lp-data:/data \
  ghcr.io/bjalbor/s3-layer-proxy:latest
```

Or with Docker Compose:

```yaml
services:
  s3proxy:
    image: ghcr.io/bjalbor/s3-layer-proxy:latest
    environment:
      S3LP_ACCESS_KEY: <choose>
      S3LP_SECRET_KEY: <choose>
      S3LP_SOURCE_ENDPOINT: https://<source>
      S3LP_SOURCE_ACCESS_KEY: <read-only key of the source>
      S3LP_SOURCE_SECRET_KEY: <...>
      S3LP_ACCESS_LOG: stdout
    volumes:
      - s3proxy-data:/data   # a bind mount must be writable for UID 65532

volumes:
  s3proxy-data:
```

Operations:
- **Data directory:** it holds all changes relative to the source. To back it up, stop the container and copy the directory.
- **Reset:** stop the container and empty the data directory. Afterwards the proxy shows exactly the state of the source again.
- **Restart:** on startup, leftovers of a previous crash are cleaned up (temp files, orphaned object and part files).
- **Transfer without registry:** `docker save <image> | gzip | ssh user@server 'gunzip | docker load'`

## Nextcloud

Example for primary object storage (`config/config.php`):

```php
'objectstore' => [
  'class' => '\\OC\\Files\\ObjectStore\\S3',
  'arguments' => [
    'bucket' => 'nextcloud',          // must exist in the source
    'hostname' => 's3proxy',
    'port' => 7070,
    'use_ssl' => false,
    'use_path_style' => true,
    'region' => 'us-east-1',          // = S3LP_REGION
    'key' => '<S3LP_ACCESS_KEY>',
    'secret' => '<S3LP_SECRET_KEY>',
    'use_presigned_url' => false,     // default; do not enable
  ],
],
```

Notes:
- **Bucket:** it must exist in the source. If it is missing, Nextcloud tries to create it, which fails because the proxy does not create buckets.
- **Presigned URLs:** keep `use_presigned_url` disabled (the default). Nextcloud then serves downloads itself instead of handing out presigned URLs of the storage.
- **Tags:** Nextcloud does not use object tags, not even when copying via `MultipartCopy`.
- **Database:** Nextcloud keeps metadata for every object in its database. A test instance needs its own copy of the database whose state matches the source – never share the production database.
- **Reset of a test environment:** stop the proxy, empty its data volume and restore the Nextcloud database to the matching state.

## Development

```bash
go build ./...
go vet ./... && gofmt -l .
go test ./...                                                 # unit tests
go test -tags integration -count=1 ./internal/integration/... # integration tests (needs Docker, starts SeaweedFS)
docker compose up --build                                     # SeaweedFS as source (:8333) + proxy (:7070)
```

With Docker Compose:
- SeaweedFS is reachable at `:8333` with `sourceadmin` / `sourcesecret`.
- The proxy is reachable at `:7070` with `devaccess` / `devsecret`.

Changes are documented in [CHANGELOG.md](CHANGELOG.md).

## License

[Apache License 2.0](LICENSE)

The S3 frontend is provided by [versitygw](https://github.com/versity/versitygw) (Apache License 2.0, Copyright 2023 Versity Software).
