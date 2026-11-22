# Changelog

Alle nennenswerten Änderungen an diesem Projekt werden in dieser Datei dokumentiert.

Das Format basiert auf [Keep a Changelog](https://keepachangelog.com/de/1.1.0/).

## [Unreleased]

### Added

- S3-Endpoint (SigV4) mit lesendem Durchreichen an die Quelle, Docker-Image und Integrationstests mit SeaweedFS
- Schreibzugriffe (PUT, DELETE, DeleteObjects) im lokalen Layer, gelöschte Quellobjekte werden per Tombstone ausgeblendet
- Listings (ListObjects v1/v2) zeigen den zusammengeführten Stand aus Quelle und lokalem Layer
- CopyObject und Multipart-Uploads (inkl. UploadPartCopy) im lokalen Layer, Aufräumen verwaister Uploads
