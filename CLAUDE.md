# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Projektstatus

Umsetzung nach `PLAN.md` (Meilensteine). Stand: Meilenstein 1 (Gerüst, nur lesendes Durchreichen an die Quelle) fertig; Schreibzugriffe liefern noch `NotImplemented`.

## Befehle

```bash
go build ./...                                    # bauen
go vet ./... && gofmt -l .                        # Lint
go test ./...                                     # Unit-Tests
go test ./internal/config -run TestLoadDefaults   # einzelner Test
go test -tags integration -count=1 ./internal/integration/...            # Integrationstests (braucht Docker)
go test -tags integration -count=1 ./internal/integration/... -run TestRange
docker compose up --build                         # SeaweedFS (:8333) + Proxy (:7070), Zugangsdaten in docker-compose.yml
```

Auf dem Entwicklungsrechner ist Go ggf. nicht installiert – dann im Container ausführen (Docker-Socket und Host-Netz für testcontainers):

```bash
docker run --rm -u $(id -u):$(id -g) --group-add $(stat -c %g /var/run/docker.sock) --network host \
  -e HOME=/tmp -e CGO_ENABLED=0 -e TESTCONTAINERS_RYUK_DISABLED=true \
  -v /var/run/docker.sock:/var/run/docker.sock -v $PWD:/src -w /src golang:1.26 go test ./...
```

## Struktur

- `cmd/s3-layer-proxy` – `main`, lädt Config, startet `internal/server`
- `internal/server` – verdrahtet Guard → `source` → `overlay` → `embedgw`; von `main` **und** Integrationstests genutzt
- `internal/source` – `Reader`-Interface (nur lesende Methoden), SDK-Fehler → `s3err`; `Guard` (RoundTripper) lässt nur GET/HEAD durch und zählt
- `internal/overlay` – das `backend.Backend`; `bucketCache` puffert Bucket-Existenz (versitygw ruft `GetBucketAcl` bei jedem Request)
- `internal/config` – `S3LP_*`-Umgebungsvariablen (`Load(getenv)` für Tests)
- `internal/integration` – Build-Tag `integration`; `TestMain` startet SeaweedFS (testcontainers), befüllt die Quelle direkt, startet den Proxy einmal pro Prozess und prüft am Ende, dass die Quelle unverändert ist (SHA-256 aller Objekte) und `Guard.Blocked() == 0`
- `dev/seaweedfs-s3.json` – Zugangsdaten der SeaweedFS-Quelle (Tests und Compose)

Hinweise: versitygw übergibt nicht gesetzte Parameter teils als Zeiger auf `""` → vor dem Weiterreichen an die Quelle mit `nonEmpty` filtern. Inputs nie 1:1 an die Quelle geben, sondern neu aufbauen (sonst landen z. B. `ExpectedBucketOwner` oder Response-Overrides bei der Quelle). `EncodingType` nicht an die Quelle weitergeben – der versitygw-Controller kodiert die Keys selbst.

## Rahmenbedingungen

- **Sprache:** Go
- **Betrieb:** Docker-Container
- **Authentifizierung:** AWS Signature V4 in beide Richtungen – der Proxy prüft SigV4-signierte Client-Requests und signiert seine eigenen (lesenden) Requests an die Quelle mit eigenen Zugangsdaten.
- **API-Umfang (v1):** GetObject, HeadObject, PutObject, DeleteObject, DeleteObjects, ListObjectsV2, ListObjects (v1), Multipart Upload inkl. UploadPartCopy, Range-Requests, CopyObject. Bucket-Verwaltung (Create/Delete), ACL-/Tagging-/Versioning-Schreibzugriffe → `NotImplemented`.
- **Buckets:** 1:1 zur Quelle durchgereicht; der lokale Layer ist pro Bucket getrennt.
- **Lesen aus der Quelle:** nur Streaming, kein Lese-Cache.
- **Lokaler Layer:** Objektdaten als Dateien in einem Datenverzeichnis (Docker-Volume); Metadaten, Tombstones und Multipart-Status in **bbolt** (pure Go, kein CGO).
- **S3-Frontend:** versitygw, eingebettet über `github.com/versity/versitygw/embedgw` (übernimmt SigV4 inkl. Chunk-/Trailer-Signaturen, Routing, XML). Wir implementieren nur ein eigenes `backend.Backend` (Overlay). Gewählt nach Spike gegen gofakes3 (keine SigV4-Prüfung, Datenkorruption bei signierten Chunks in Multipart-Parts). Fallstricke:
  - Das mitgelieferte `backend/s3proxy` darf **nicht** verwendet werden – es schreibt ACLs/Metadaten in einen Meta-Bucket der Quelle.
  - `GetObjectLockConfiguration`, `GetBucketVersioning`, `GetBucketPolicy`, `GetBucketCors` müssen „nicht konfiguriert“ liefern (`ErrObjectLockConfigurationNotFound`, leeres Output, `ErrNoSuchBucketPolicy`, `ErrNoSuchCORSConfiguration`); `BackendUnsupported` liefert 501 und bricht damit PUT/COPY/DELETE.
  - `GetBucketAcl` wird bei jedem Request aufgerufen; `nil` = Owner ist Root-Account, unbekannter Bucket → `ErrNoSuchBucket`.
  - `embedgw` erlaubt nur eine Gateway-Instanz pro Prozess (relevant für Tests → Start in `TestMain`).
  - Checksummen (`x-amz-checksum-*`) prüft das Backend selbst, z. B. mit `s3api/utils.NewHashReader` (wie `backend/posix`).
  - Nützliche Helfer: `backend.ParseObjectRange`, `backend.ParseCopySource`, `backend.EvaluatePreconditions`, `backend.ComputeMultipartETagFromPartETags`.
- **Konfiguration:** über Umgebungsvariablen (Quell-Endpoint, Quell-Credentials, Client-Credentials, Datenverzeichnis, Port). Zunächst ein statisches Client-Credential-Paar.

## Zweck

Der S3 Layer Proxy bietet S3-kompatible Grundfunktionalität vor einem bestehenden S3-Speicher (der „Quelle“) und legt einen lokalen Schreib-Layer (Copy-on-Write / Overlay) darüber.

**Harte Invariante:** Auf die Quelle werden unter keinen Umständen schreibende Zugriffe ausgeführt. Jeder Codepfad, der mit der Quelle spricht, darf nur lesende Operationen (GET/HEAD/LIST) verwenden. Am besten wird das strukturell abgesichert (z. B. ein Quell-Client, der nur Lese-Methoden anbietet).

## Verhalten (Lese-/Schreibpfad)

- **Lesen:** zuerst lokaler Layer; existiert das Objekt dort, wird es von dort ausgeliefert. Sonst aus der Quelle holen (Streaming oder mit Zwischenspeicherung). Existiert es in keinem der beiden: S3-konformer Fehler (NoSuchKey).
- **Schreiben:** immer in den lokalen Layer (eigenes Dateisystem), unabhängig davon, ob das Objekt in der Quelle existiert. Der Proxy merkt sich die Existenz lokal gespeicherter Objekte; lokale Objekte überdecken gleichnamige Objekte der Quelle bei späteren Lesezugriffen.
- **Löschen:** über Tombstones im lokalen Layer. Ein gelöschtes Objekt ist danach für Clients nicht mehr sichtbar (NoSuchKey, fehlt im Listing), auch wenn es in der Quelle weiter existiert. Ein erneutes PUT hebt den Tombstone auf.
- **Listing:** ListObjectsV2 führt Quelle und lokalen Layer zusammen: lokale Objekte überdecken Quellobjekte, Tombstones blenden sie aus. Prefix, Delimiter und Pagination müssen über beide Ebenen hinweg korrekt sein.
- **CopyObject:** Das Ziel liegt immer im lokalen Layer. Die Kopierquelle wird wie beim Lesen aufgelöst (lokal → Quelle). Es wird also nie serverseitig in der Quelle kopiert.

## Geplante Teststrategie (Integrationstests)

- SeaweedFS in Docker als Quellsystem
- Quelle mit zufälligen Testdaten befüllen
- Proxy mit den Szenarien aus `DESCRIPTION.md` abfragen (Datei nur in Quelle, nirgends vorhanden, neu geschrieben, Quelle überschrieben) und prüfen, ob die richtigen Inhalte geliefert werden
- Abschließend prüfen, dass die Daten in der Quelle unverändert sind (z. B. Checksummen vorher/nachher vergleichen)
