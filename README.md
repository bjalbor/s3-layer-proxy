# S3 Layer Proxy

S3-kompatibler Endpoint mit lokalem Schreib-Layer vor einem bestehenden S3-Speicher (der „Quelle“).

- **Lesen:** Objekte kommen aus dem lokalen Layer, falls dort vorhanden, sonst gestreamt aus der Quelle.
- **Schreiben, Überschreiben, Löschen, Kopieren, Multipart:** Das passiert ausschließlich im lokalen Layer.
- **Auf die Quelle wird unter keinen Umständen geschrieben.**

Typischer Einsatz: Eine Anwendung (z. B. Nextcloud) arbeitet mit einem Produktiv-Datenbestand, darf ihn aber nicht verändern, etwa in Test-, Schulungs- oder Migrationsumgebungen.

## Funktionsweise

```
Client ──SigV4──▶ S3 Layer Proxy ──┬──▶ lokaler Layer (Dateien + Index)   lesen/schreiben
                                   └──▶ Quelle (S3)                         nur GET/HEAD
```

| Situation | Verhalten |
|---|---|
| Objekt nur in der Quelle | wird aus der Quelle geliefert |
| Objekt nirgends vorhanden | `NoSuchKey` |
| Objekt geschrieben (neu oder Quellobjekt überschrieben) | liegt im Layer und überdeckt die Quelle |
| Quellobjekt gelöscht | Löschmarkierung (Tombstone) im Layer, das Objekt ist danach unsichtbar |
| Listing | gemeinsamer Stand aus Quelle und Layer |

Schutz der Quelle:
- Der Quell-Client bietet nur Lesemethoden.
- Der HTTP-Transport lässt nur `GET` und `HEAD` durch.
- Die Integrationstests prüfen nach jedem Lauf per Checksumme, dass die Quelle unverändert ist.

Für die Quelle sollten trotzdem Zugangsdaten **nur mit Leserechten** verwendet werden.

### Unterstützte S3-Operationen

- **Objekte:** GetObject, HeadObject (inkl. Range, `partNumber`, If-Header, Checksummen), PutObject (inkl. bedingter PUTs, Content-MD5, `x-amz-checksum-*`, aws-chunked), DeleteObject, DeleteObjects, CopyObject
- **Listing:** ListObjectsV2, ListObjects (v1)
- **Multipart:** Create, UploadPart, UploadPartCopy, ListParts, ListMultipartUploads, Abort, Complete
- **Buckets:** ListBuckets, HeadBucket (Buckets werden 1:1 aus der Quelle übernommen)

Nicht unterstützt (`NotImplemented`):
- Anlegen und Löschen von Buckets
- Versionierung
- ACL-, Policy-, Lifecycle- und Tagging-Schreibzugriffe

`GetObjectTagging` liefert eine leere Liste. Presigned URLs (Signatur im Query-String) sind nicht getestet.

## Konfiguration

Konfiguriert wird ausschließlich über Umgebungsvariablen.

| Variable | Bedeutung | Standard |
|---|---|---|
| `S3LP_ACCESS_KEY`, `S3LP_SECRET_KEY` | Zugangsdaten der Clients (SigV4) | **Pflicht** |
| `S3LP_SOURCE_ENDPOINT` | URL der Quelle, z. B. `https://s3.example.com` | **Pflicht** |
| `S3LP_SOURCE_ACCESS_KEY`, `S3LP_SOURCE_SECRET_KEY` | Zugangsdaten für die Quelle (Leserechte genügen) | **Pflicht** |
| `S3LP_SOURCE_REGION` | Region für die Signatur gegenüber der Quelle | `us-east-1` |
| `S3LP_SOURCE_PATH_STYLE` | Path-Style-Adressierung der Quelle (`false` für virtual-hosted, z. B. AWS) | `true` |
| `S3LP_LISTEN` | Adresse des S3-Endpoints | `:7070` |
| `S3LP_REGION` | Region, mit der Clients signieren müssen | `us-east-1` |
| `S3LP_DATA_DIR` | Verzeichnis des lokalen Layers | `/data` |
| `S3LP_MULTIPART_MAX_AGE` | unvollständige Multipart-Uploads werden danach entfernt (`0` = nie) | `168h` |
| `S3LP_BUCKET_CACHE_TTL` | wie lange die Existenz eines Buckets in der Quelle gecacht wird | `30s` |
| `S3LP_ACCESS_LOG` | Access-Log im AWS-Format: `stdout`, `stderr` oder Dateipfad (leer = aus) | leer |
| `S3LP_LOG_LEVEL` | `info` oder `debug` (Request-Details, Secrets maskiert) | `info` |

Der Health-Check `GET /_health` ist ohne Authentifizierung erreichbar.

Der Proxy spricht nach außen nur HTTP. Wenn TLS nötig ist, übernimmt das ein vorgeschalteter Reverse-Proxy. Alternativ läuft der Client im selben Docker-Netz.

Für eine Quelle mit eigener CA kann über `SSL_CERT_FILE` eine CA-Datei angegeben werden.

## Betrieb mit Docker

```bash
docker build -t s3-layer-proxy .
docker run -d --name s3-layer-proxy -p 7070:7070 \
  -e S3LP_ACCESS_KEY=... -e S3LP_SECRET_KEY=... \
  -e S3LP_SOURCE_ENDPOINT=https://s3.example.com \
  -e S3LP_SOURCE_ACCESS_KEY=... -e S3LP_SOURCE_SECRET_KEY=... \
  -v s3lp-data:/data \
  s3-layer-proxy
```

Zum Container:
- **Benutzer:** Er läuft als Nicht-Root-Benutzer (`nonroot`, UID 65532). Ein per Bind-Mount eingebundenes Datenverzeichnis muss für diese UID schreibbar sein. Ein Docker-Volume funktioniert ohne weitere Einstellung.
- **Datenverzeichnis:** Es enthält alle Änderungen gegenüber der Quelle. Für eine Sicherung den Container stoppen, dann das Verzeichnis kopieren.
- **Zurücksetzen:** Container stoppen und das Datenverzeichnis leeren. Danach zeigt der Proxy wieder genau den Stand der Quelle.
- **Neustart:** Beim Start werden Reste eines vorherigen Absturzes aufgeräumt (Temp-Dateien, verwaiste Objekt- und Part-Dateien).

Für die Entwicklung startet `docker compose up --build` den Proxy zusammen mit SeaweedFS als Quelle:
- SeaweedFS ist unter `:8333` erreichbar, mit `quelleadmin` / `quellesecret`.
- Der Proxy ist unter `:7070` erreichbar, mit `devaccess` / `devsecret`.

## Nextcloud

Beispiel für den Primary Object Storage (`config/config.php`):

```php
'objectstore' => [
  'class' => '\\OC\\Files\\ObjectStore\\S3',
  'arguments' => [
    'bucket' => 'nextcloud',          // muss in der Quelle existieren
    'hostname' => 's3-layer-proxy',
    'port' => 7070,
    'use_ssl' => false,
    'use_path_style' => true,
    'region' => 'us-east-1',          // = S3LP_REGION
    'key' => '<S3LP_ACCESS_KEY>',
    'secret' => '<S3LP_SECRET_KEY>',
    'use_presigned_url' => false,     // Standard; nicht aktivieren
  ],
],
```

Hinweise:
- **Bucket:** Er muss in der Quelle existieren. Fehlt er, versucht Nextcloud ihn anzulegen, und das schlägt fehl, weil der Proxy keine Buckets anlegt.
- **Presigned URLs:** `use_presigned_url` muss aus bleiben, das ist der Standard. Dann liefert Nextcloud Downloads selbst aus, statt vorsignierte URLs des Speichers herauszugeben.
- **Tags:** Nextcloud nutzt keine Object-Tags, auch nicht beim Kopieren über `MultipartCopy`.
- **Datenbank:** Nextcloud speichert zu jedem Objekt Metadaten in seiner Datenbank. Für einen konsistenten Testbetrieb braucht Nextcloud eine eigene Kopie der Datenbank, deren Stand zur Quelle passt.

## Entwicklung

```bash
go build ./...
go vet ./... && gofmt -l .
go test ./...                                                 # Unit-Tests
go test -tags integration -count=1 ./internal/integration/... # Integrationstests (Docker nötig, startet SeaweedFS)
```

Details zur Architektur stehen in `CLAUDE.md` und `PLAN.md`.
