# Umsetzungsplan: Overlay-Backend

> **Status (2026-11-22):** Meilensteine 0–5 umgesetzt. Abweichungen/Ergänzungen gegenüber dem Plan: `GetObjectTagging` (leere Liste, für die aws cli), `S3LP_BUCKET_CACHE_TTL` und `S3LP_ACCESS_LOG`, GET/HEAD mit `partNumber`. Bewusst nicht umgesetzt: Object-Tags und Presigned URLs (für Nextcloud nicht notwendig, siehe `CLAUDE.md`).

Stand: 2026-11-22 · Grundlage: `DESCRIPTION.md`, `CLAUDE.md`

## Architektur

```
Client ──SigV4──▶ versitygw (embedgw) ──▶ overlay.Backend ──┬──▶ layer (Dateien + bbolt)   lesen/schreiben
                                                            └──▶ source.Reader ──▶ Quelle   nur GET/HEAD
```

### Paketstruktur

| Paket | Aufgabe |
|---|---|
| `cmd/s3-layer-proxy` | `main`: Konfiguration laden, Komponenten verdrahten, `embedgw.RunVersityGW` starten, Shutdown per Signal |
| `internal/config` | Umgebungsvariablen lesen und validieren |
| `internal/source` | Lesender Zugriff auf die Quelle (aws-sdk-go-v2) |
| `internal/layer` | Lokaler Layer: Objektdateien, bbolt-Index, Tombstones, Multipart-Status |
| `internal/overlay` | Implementiert `backend.Backend`: verbindet `layer` und `source`, Listing-Merge |
| `internal/integration` | Integrationstests mit SeaweedFS (testcontainers-go) |

## Nur lesender Zugriff auf die Quelle (mehrfach abgesichert)

1. **Typsystem:** `source.Reader` ist ein Interface mit ausschließlich `HeadBucket`, `ListBuckets`, `HeadObject`, `GetObject` und `ListObjectsV2`. `overlay` kennt nur dieses Interface, nie den `*s3.Client`.
2. **Transport:** Der HTTP-Client zur Quelle bekommt einen `RoundTripper`, der jede Methode außer `GET` und `HEAD` mit einem Fehler abweist, bevor sie das Netz erreicht. Ein Unit-Test prüft das.
3. **Integrationstest:** Checksummen aller Quellobjekte vor und nach dem Testlauf vergleichen. Zusätzlich zählt der Guard-RoundTripper im Test alle Requests und muss 0 schreibende melden.
4. **Betrieb:** Für die Quelle möglichst Zugangsdaten nur mit Leserechten verwenden. Das wird in der README dokumentiert.

## Lokaler Layer (`internal/layer`)

**Ablage**
- `DATA_DIR/objects/<bucket>/<id>`: Objektdaten. `<id>` ist eine zufällige ID, *nicht* der Key. So gibt es keine Probleme mit `..`, Sonderzeichen, Key-Längen oder Keys wie `a` und `a/b` gleichzeitig.
- `DATA_DIR/uploads/<uploadId>/<partNr>`: Multipart-Parts
- `DATA_DIR/tmp/`: temporäre Dateien beim Schreiben, im selben Dateisystem, damit `rename` atomar ist
- `DATA_DIR/index.db`: bbolt

**bbolt-Index**
- Pro Bucket ein bbolt-Bucket `obj/<bucket>`, Key = Objekt-Key (Bytes), Wert = JSON:
  `{state: live|tombstone, file, size, etag, contentType, contentEncoding, …, metadata, checksums, modified}`
- `uploads`: uploadId → `{bucket, key, metadata, initiated, parts: {nr: {file, size, etag, checksum}}}`
- bbolt sortiert Keys bytewise, genauso wie S3 (UTF-8-binär). Ein Cursor liefert damit direkt die sortierte Folge für den Listing-Merge.

**Schreibvorgang (PUT):** Body in eine Temp-Datei streamen und dabei MD5 (ETag) und die angeforderte Checksumme berechnen und prüfen. Dafür wird `utils.NewHashReader` aus versitygw wiederverwendet, wie im posix-Backend. Danach `fsync`, `rename` nach `objects/…` und bbolt-Commit. Erst nach erfolgreichem Commit wird eine ältere Datei desselben Keys gelöscht. Laufende Leser behalten unter Linux ihren offenen File-Handle.

**Aufräumen beim Start:** `tmp/` leeren. Dateien in `objects/`, auf die kein Index-Eintrag verweist, löschen, z. B. nach einem Absturz zwischen `rename` und Commit.

## Operationen (`internal/overlay`)

| Operation | Verhalten |
|---|---|
| `ListBuckets`, `HeadBucket` | aus der Quelle (1:1). Bucket-Existenz wird kurz gecacht (TTL, z. B. 30 s), weil versitygw bei *jedem* Request `GetBucketAcl` aufruft |
| `GetBucketAcl` | Bucket existiert → `nil` (Owner = Root), sonst `NoSuchBucket` |
| `GetObjectLockConfiguration`, `GetBucketVersioning`, `GetBucketPolicy`, `GetBucketCors` | „nicht konfiguriert“ (siehe `CLAUDE.md`) |
| `GetObject`, `HeadObject` | Index: `live` → aus Datei (Range über `backend.ParseObjectRange`, Bedingungen über `backend.EvaluatePreconditions`). `tombstone` → `NoSuchKey`. Kein Eintrag → an die Quelle durchreichen (Range und If-Header 1:1) und den Body streamen |
| `PutObject` | immer in den Layer und ersetzt einen eventuellen Tombstone |
| `DeleteObject` | Lokale Datei entfernen. Existiert der Key in der Quelle (HEAD), wird ein Tombstone geschrieben, sonst wird der Index-Eintrag gelöscht. Antwort immer 204 (S3-Semantik) |
| `DeleteObjects` | Schleife über `DeleteObject` |
| `CopyObject` | Kopierquelle wie beim Lesen auflösen (Layer → Quelle) und in den Layer streamen. `MetadataDirective` COPY/REPLACE beachten |
| Multipart (`Create`, `UploadPart`, `UploadPartCopy`, `ListParts`, `ListMultipartUploads`, `Abort`, `Complete`) | vollständig lokal. Complete prüft Part-ETags und die Mindestgröße (5 MiB außer beim letzten Part), fügt die Parts zu einer Objektdatei zusammen und berechnet den Multipart-ETag (`backend.ComputeMultipartETagFromPartETags`). Verwaiste Uploads werden nach konfigurierbarer Zeit (Standard 7 Tage) entfernt |
| `ListObjectsV2`, `ListObjects` (v1) | Merge, siehe unten |
| `CreateBucket`, `DeleteBucket`, ACL-, Tagging- und Versioning-Schreibzugriffe usw. | `NotImplemented` (über `BackendUnsupported`) |

### Listing-Merge

- Zwei sortierte Ströme werden zusammengeführt: die Quelle (seitenweise `ListObjectsV2` mit Prefix und Delimiter) und der bbolt-Cursor (Prefix-Scan).
- Gleicher Key in beiden Strömen: Der lokale Eintrag gewinnt. Ein Tombstone blendet den Key aus. Lokale `live`-Einträge werden mit ihren eigenen Metadaten (Größe, ETag, Datum) gelistet.
- **Delimiter:** Lokale Keys werden in CommonPrefixes gruppiert. Ein CommonPrefix der Quelle ist nur dann zweifelhaft, wenn unter diesem Prefix lokale Tombstones existieren, was ein bbolt-Range-Scan schnell beantwortet. Nur in diesem Fall prüft der Proxy per Zusatz-Listing der Quelle, ob mindestens ein nicht verdeckter Key übrig bleibt. Im Normalfall entstehen so keine Zusatzkosten.
- **Pagination:** Ein eigener, undurchsichtiger ContinuationToken enthält den zuletzt gelieferten Key bzw. CommonPrefix (base64). Fortgesetzt wird bei der Quelle über `StartAfter`. Nach einem CommonPrefix setzt `StartAfter` auf den Prefix mit inkrementiertem letztem Byte und überspringt so den gesamten Teilbaum.
- Der Merge wird als reine Funktion über zwei Iteratoren umgesetzt und ausführlich mit Tabellentests geprüft (Unit-Tests ohne Quelle).

### Fehler-Mapping der Quelle

Fehler von aws-sdk-go-v2 werden auf `s3err` abgebildet: `NoSuchKey` bzw. `NotFound`, `NoSuchBucket`, `InvalidRange`, `PreconditionFailed`, 304 `NotModified`. Andere Fehler werden als `InternalError` geloggt und durchgereicht. Bei Fehlern der Quelle meldet der Proxy dem Client nie „AccessDenied“, um nichts über die Quelle preiszugeben.

## Konfiguration (Umgebungsvariablen, Präfix `S3LP_`)

| Variable | Bedeutung | Standard |
|---|---|---|
| `S3LP_LISTEN` | Adresse des S3-Endpoints | `:7070` |
| `S3LP_ACCESS_KEY`, `S3LP_SECRET_KEY` | Client-Zugangsdaten (SigV4) | Pflicht |
| `S3LP_REGION` | Region für die Signaturprüfung | `us-east-1` |
| `S3LP_DATA_DIR` | lokaler Layer | `/data` |
| `S3LP_SOURCE_ENDPOINT` | Quelle | Pflicht |
| `S3LP_SOURCE_ACCESS_KEY`, `S3LP_SOURCE_SECRET_KEY`, `S3LP_SOURCE_REGION` | Signatur gegenüber der Quelle | Pflicht / `us-east-1` |
| `S3LP_SOURCE_PATH_STYLE` | Path-Style-Adressierung | `true` |
| `S3LP_MULTIPART_MAX_AGE` | verwaiste Uploads entfernen nach | `168h` |
| `S3LP_LOG_LEVEL` | `info` / `debug` | `info` |

## Docker

Multi-Stage-Build mit `golang:1.26` und `CGO_ENABLED=0`, Laufzeit-Image `gcr.io/distroless/static`. Der Container läuft als Nicht-Root, `VOLUME /data`, `EXPOSE 7070`, mit einem Health-Endpoint (`embedgw.Config.HealthPath`). Dazu kommt ein `docker-compose.yml` für die lokale Entwicklung mit SeaweedFS als Quelle.

## Tests

- **Unit:** `layer` (Schreiben, Überschreiben, Tombstones, Absturz-Recovery), Listing-Merge (Tabellentests), Guard-RoundTripper, Config
- **Integration** (`go test -tags integration ./internal/integration/...`):
  - SeaweedFS über testcontainers-go starten und Buckets mit zufälligen Testdaten befüllen (direkt, nicht über den Proxy)
  - Proxy im Testprozess starten. `embedgw` erlaubt nur eine Instanz pro Prozess, daher wird er einmal in `TestMain` gestartet.
  - Szenarien aus `DESCRIPTION.md`: Datei nur in der Quelle, nirgends vorhanden, neu geschrieben, Quelle überdeckt. Dazu Delete mit Tombstone, Listing-Merge mit Delimiter und Pagination, Copy (Quelle → Layer), Multipart, Range
  - Clients: aws-sdk-go-v2 und minio-go (signierte Chunks), Testfälle aus `spike/sdktest` und `spike/miniotest` übernehmen
  - Am Ende: Checksummen der Quelle unverändert, 0 schreibende Requests am Guard

## Meilensteine

0. **Vorbereitung:** `git init` mit `master` und `develop`, Arbeitsbranch für Meilenstein 1. `spike/` entfernen, nachdem die Testfälle übernommen sind.
1. **Gerüst:** `go.mod`, `config`, `source` mit Guard, `overlay` nur lesend (reines Durchreichen), `main`, Dockerfile, Testinfrastruktur mit SeaweedFS. Danach: `CLAUDE.md` um Build- und Testbefehle ergänzen.
2. **Lokaler Layer:** `layer` mit bbolt, PUT, GET und HEAD aus dem Layer, DELETE mit Tombstones, DeleteObjects
3. **Listing-Merge:** ListObjectsV2 und v1
4. **Copy und Multipart:** CopyObject, Multipart inklusive UploadPartCopy, Aufräumen verwaister Uploads
5. **Härtung:** Recovery beim Start, Fehler-Mapping, Logging, README, CHANGELOG

Jeder Meilenstein endet mit grünen Unit- und Integrationstests.
