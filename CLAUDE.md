# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project status

Feature-complete for v1 (all planned milestones implemented). User and operations documentation: `README.md`. Public repository `github.com/bjalbor/s3-layer-proxy`.

## Project rules

These override the global rules where they differ:

- **Branches:** `main` (releases) and `develop`; this project uses `main` instead of `master` – the global rules about `master` apply to `main` here. Only `main`, `develop` and agreed tags are pushed.
- **Language:** code comments, log/error messages, README, CHANGELOG and commit messages are in **English**. Communication with the user stays German.
- **CHANGELOG.md:** Keep a Changelog, in English, new entries under `## [Unreleased]`.
- **Tags:** `V<x.y.z>` for releases, `V<x.y.z>.rc.<n>` for release candidates (same scheme as the user's other projects). Tags only on `main`, set by hand and only after agreement with the user. Before tagging, rename `## [Unreleased]` to `## [<x.y.z>] - <date>` or `## [<x.y.z>-rc.<n>] - <date>` and add a new empty `## [Unreleased]` – the pipeline refuses a release without a matching section.
- **CI** (`.github/workflows/ci.yml`): every push to `develop`/`main` runs gofmt, vet, unit and integration tests. Images go to `ghcr.io/bjalbor/s3-layer-proxy`: `develop` → `:develop`; `main` without tag → no image; `V<x.y.z>.rc.<n>` → `:<x.y.z>-rc.<n>` + GitHub pre-release; `V<x.y.z>` → `:<x.y.z>` + `:latest` + GitHub release. Release tags are only built if the commit is on `main`.
- No version file; the version only comes from the tag (image label).

## Commands

```bash
go build ./...                                    # build
go vet ./... && gofmt -l .                        # lint
go test ./...                                     # unit tests
go test ./internal/config -run TestLoadDefaults   # single test
go test -tags integration -count=1 ./internal/integration/...            # integration tests (needs Docker)
go test -tags integration -count=1 ./internal/integration/... -run TestRange
docker compose up --build                         # SeaweedFS (:8333) + proxy (:7070), credentials in docker-compose.yml
```

Go may not be installed on the development machine – then run it in a container (Docker socket and host network for testcontainers):

```bash
docker run --rm -u $(id -u):$(id -g) --group-add $(stat -c %g /var/run/docker.sock) --network host \
  -e HOME=/tmp -e CGO_ENABLED=0 -e TESTCONTAINERS_RYUK_DISABLED=true \
  -v /var/run/docker.sock:/var/run/docker.sock -v $PWD:/src -w /src golang:1.26 go test ./...
```

The race detector (`go test -race`) needs `CGO_ENABLED=1`.

## Structure

- `cmd/s3-layer-proxy` – `main`, loads config, starts `internal/server`
- `internal/server` – wires guard → `source` → `overlay` → `embedgw`; used by `main` **and** the integration tests
- `internal/source` – `Reader` interface (read methods only), SDK errors → `s3err` (other source errors become InternalError, e.g. AccessDenied of the source must not reach the client as AccessDenied); `Guard` (RoundTripper) lets only GET/HEAD through and counts; `NewTransport` with timeouts for dial, TLS and response headers (no body limit)
- `internal/overlay` – the `backend.Backend`: `read.go` (resolution: layer live → layer, tombstone → `NoSuchKey`, no entry → source), `write.go` (PUT/DELETE, conditional requests; DELETE on an existing tombstone without If-Match does not ask the source), `checksum.go`, `copy.go` (CopyObject; `openCopySource` resolves the copy source like GET, copy-source conditions always yield 412), `multipart.go` (fully local; object checksum: FULL_OBJECT is computed over the data while concatenating, default CRC64NVME, COMPOSITE from the part checksums; `PartSizes` in the entry for GET/HEAD with `partNumber`), `list.go` (merge of source and layer for ListObjects v1/v2: `sourceIter` + `localIter` (grouped by delimiter), local entry wins; a CommonPrefix with only tombstones below is re-checked via `sourceGroupVisible`; pagination uses the last returned name as lower bound – own token `s3lp1:`+name base64, passed to the source as `StartAfter`; `list_test.go` compares random scenarios with a reference implementation); `bucketCache` caches bucket existence (versitygw calls `GetBucketAcl` on every request, also before writes – so bucket existence is checked up front)
- `internal/layer` – local layer without S3 types: `Stage` (body → `tmp/`, MD5/size) + `Commit` (rename to `objects/<id[:2]>/<id>`, fsync of the directory, bbolt entry, optional `check` for conditional PUTs atomically inside the write transaction; a replaced file is deleted only after the commit). `OpenObject` retries if the file was replaced between lookup and open. `recover` on open empties `tmp/`, deletes unreferenced object and part files and warns about live entries whose file is missing (they are not removed – that would silently expose the source version). Multipart (`multipart.go`): uploads in bbolt bucket `uploads`, parts under `uploads/<id>/`; `ConcatParts` → `Commit` → `DeleteUpload`; `CleanupUploads` removes old uploads (called periodically by the backend according to `S3LP_MULTIPART_MAX_AGE`)
- Checksums: without trailer `utils.NewHashReader` verifies/computes (default CRC64NVME); with aws-chunked and trailer the body is a `middlewares.ChecksumReader` and versitygw verifies itself – get the value via `Checksum()` after reading
- `internal/config` – `S3LP_*` environment variables (`Load(getenv)` for tests); full list in `README.md`
- `internal/integration` – build tag `integration`; `TestMain` starts SeaweedFS (testcontainers) and fills the source directly (bucket `source` for read tests only, `overlay` for write tests, `merge` + reference `expected-merge` for the listing merge: same operations through the proxy and directly in SeaweedFS; `expected-*` is excluded from the unchanged check. SeaweedFS keeps listing empty "folders" as CommonPrefix for a while – the reference is therefore aligned with AWS semantics). The proxy runs inside the test process (`startProxy`/`restartProxy` with the same port and data directory, e.g. for the persistence test). At the end the test verifies that the source is unchanged (SHA-256 of all objects) and that no write request was blocked by the guard (summed over all proxy instances)
- `dev/seaweedfs-s3.json` – credentials of the SeaweedFS source (tests and compose)
- `.github/workflows/ci.yml` – see project rules

Notes: versitygw partly passes unset parameters as pointers to `""` → filter with `nonEmpty` before passing them to the source. Never pass inputs 1:1 to the source, always rebuild them (otherwise e.g. `ExpectedBucketOwner` or response overrides reach the source). Do not pass `EncodingType` to the source – the versitygw controller encodes the keys itself. versitygw writes internal errors to stderr itself.

## Constraints

- **Language:** Go
- **Operation:** Docker container (distroless, non-root UID 65532, port 7070, plain HTTP – TLS is not required, a reverse proxy can be put in front)
- **Authentication:** AWS Signature V4 in both directions – the proxy verifies SigV4-signed client requests and signs its own (read) requests to the source with its own credentials.
- **API scope (v1):** GetObject, HeadObject, PutObject, DeleteObject, DeleteObjects, ListObjectsV2, ListObjects (v1), multipart upload incl. UploadPartCopy, range requests, CopyObject. Bucket management (create/delete), writing ACLs/tags/versioning → `NotImplemented`.
- **Buckets:** passed through 1:1 from the source; the local layer is separated per bucket.
- **Reading from the source:** streaming only, no read cache.
- **Local layer:** object data as files in a data directory (Docker volume); metadata, tombstones and multipart state in **bbolt** (pure Go, no CGO).
- **S3 frontend:** versitygw, embedded via `github.com/versity/versitygw/embedgw` (handles SigV4 incl. chunk/trailer signatures, routing, XML). We only implement our own `backend.Backend` (overlay). Chosen after a spike against gofakes3 (no SigV4 verification, data corruption with signed chunks in multipart parts). Pitfalls:
  - The bundled `backend/s3proxy` must **not** be used – it writes ACLs/metadata into a meta bucket of the source.
  - `GetObjectLockConfiguration`, `GetBucketVersioning`, `GetBucketPolicy`, `GetBucketCors` must return "not configured" (`ErrObjectLockConfigurationNotFound`, empty output, `ErrNoSuchBucketPolicy`, `ErrNoSuchCORSConfiguration`); `BackendUnsupported` returns 501 and thereby breaks PUT/COPY/DELETE.
  - `GetBucketAcl` is called on every request; `nil` = owner is the root account, unknown bucket → `ErrNoSuchBucket`.
  - `embedgw` allows only one gateway instance per process (relevant for tests → start in `TestMain`).
  - The backend verifies checksums (`x-amz-checksum-*`) itself, e.g. with `s3api/utils.NewHashReader` (like `backend/posix`).
  - Useful helpers: `backend.ParseObjectRange`, `backend.ParseCopySource`, `backend.EvaluatePreconditions`, `backend.ComputeMultipartETagFromPartETags`.
- **Object tags: currently not needed** (checked 2026-11-22). Nextcloud (object storage `lib/private/Files/ObjectStore/S3*.php`, external storage `AmazonS3.php`) does not call any tagging operations. The `Aws\S3\MultipartCopy` used by Nextcloud reads/writes tags only with `tags_directive` COPY/REPLACE (default `UNSPECIFIED` = no tag operations); Nextcloud does not set the option. Implementation therefore: tags are not stored, `GetObjectTagging` returns an empty set for existing objects (needed by the aws cli, which calls it before multipart copies from 8 MiB and on `s3 mv`), `PutObjectTagging`/`DeleteObjectTagging` → `NotImplemented`, `x-amz-tagging` on PUT is ignored. Re-evaluate if other clients need tags.
- **Presigned URLs: currently not needed** (checked 2026-11-22). Nextcloud creates presigned GET URLs for direct downloads only if `use_presigned_url` is set in the S3 configuration (default `false`; applies to primary object storage and external storage, both via `S3ConnectionTrait::isUsePresignedUrl()`). Do not enable `use_presigned_url` when running with the proxy. Query-string signatures (presigned) are untested; re-evaluate if a client needs them.
- **Nextcloud:** the bucket must exist in the source – Nextcloud checks it via HeadBucket (`verify_bucket_exists`, default true) and only tries `CreateBucket` if it is missing, which returns `NotImplemented`. `GetBucketVersioning` (external storage) returns "not configured". Tested successfully with Nextcloud on 2026-12-14 (release candidate).
- **Configuration:** via environment variables (source endpoint, source credentials, client credentials, data directory, port). One static client credential pair.

## Purpose

The S3 Layer Proxy offers basic S3-compatible functionality in front of an existing S3 storage (the "source") and puts a local write layer (copy-on-write / overlay) on top of it. Original description: `DESCRIPTION.md`.

**Hard invariant:** under no circumstances are writes performed on the source. Every code path that talks to the source may only use read operations (GET/HEAD/LIST). This is enforced structurally (a source client that only offers read methods, plus the guard at HTTP level).

## Behaviour (read/write path)

- **Read:** local layer first; if the object exists there, it is served from there. Otherwise it is streamed from the source. If it exists in neither: S3-compliant error (NoSuchKey).
- **Write:** always into the local layer (own file system), regardless of whether the object exists in the source. Local objects hide source objects with the same name on later reads.
- **Delete:** via tombstones in the local layer. A deleted object is no longer visible to clients (NoSuchKey, missing from listings), even if it still exists in the source. A new PUT lifts the tombstone.
- **Listing:** ListObjectsV2 merges source and local layer: local objects hide source objects, tombstones hide them. Prefix, delimiter and pagination must be correct across both levels.
- **CopyObject:** the destination is always in the local layer. The copy source is resolved like a read (local → source). Nothing is ever copied server-side in the source.

## Test strategy (integration tests)

- SeaweedFS in Docker as source system, filled with random test data
- The proxy is queried with the scenarios from `DESCRIPTION.md` (file only in the source, nowhere, newly written, source overwritten) and the delivered content is checked
- Finally the test verifies that the data in the source is unchanged (checksums before/after) and that no write request was blocked by the guard
