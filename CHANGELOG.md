# Changelog

Alle nennenswerten Änderungen an diesem Projekt werden in dieser Datei dokumentiert.

Das Format basiert auf [Keep a Changelog](https://keepachangelog.com/de/1.1.0/).

## [Unreleased]

## [1.0.0-rc.1] - 2026-11-22

### Added

- S3-Endpoint (SigV4) mit lesendem Durchreichen an die Quelle, Docker-Image und Integrationstests mit SeaweedFS
- Schreibzugriffe (PUT, DELETE, DeleteObjects) im lokalen Layer, gelöschte Quellobjekte werden per Tombstone ausgeblendet
- Listings (ListObjects v1/v2) zeigen den zusammengeführten Stand aus Quelle und lokalem Layer
- CopyObject und Multipart-Uploads (inkl. UploadPartCopy) im lokalen Layer, Aufräumen verwaister Uploads
- Access-Log im AWS-Format (`S3LP_ACCESS_LOG`), README mit Konfiguration, Betrieb und Nextcloud-Hinweisen

### Changed

- Timeouts für Verbindungen zur Quelle, Verzeichnis-fsync beim Ablegen von Dateien im lokalen Layer
