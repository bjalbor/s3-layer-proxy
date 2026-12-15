# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

## [1.0.0] - 2026-12-15

First stable release. No changes since 1.0.0-rc.1, which was tested successfully with Nextcloud.

## [1.0.0-rc.1] - 2026-12-15

### Added

- S3 endpoint (SigV4) that streams reads from the source, Docker image and integration tests with SeaweedFS
- Writes (PUT, DELETE, DeleteObjects) in the local layer; deleted source objects are hidden by tombstones
- Listings (ListObjects v1/v2) show the merged state of source and local layer
- CopyObject and multipart uploads (incl. UploadPartCopy) in the local layer, cleanup of orphaned uploads
- Access log in AWS format (`S3LP_ACCESS_LOG`), README with configuration, operations and Nextcloud notes
- GitHub Actions pipeline with images in the GitHub Container Registry and GitHub releases
- Apache License 2.0

### Changed

- Timeouts for connections to the source, directory fsync when storing files in the local layer
- Project language is English (code comments, log messages, documentation)
