# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Projektstatus

Das Repository enthält bisher nur die fachliche Beschreibung (`DESCRIPTION.md`). Build-, Lint- und Testbefehle sind noch nicht festgelegt – diese Datei ergänzen, sobald sie existieren.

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
