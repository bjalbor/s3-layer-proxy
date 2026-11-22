### S3 Layer Proxy

Der S3 Layer Proxy stellt die Grundfunktionialität eines S3 Speichers zur Verfügung mit einem lokalen Layer, der schreibende Zugriffe von der Quelle fernhält. Auf die Quelle werden unter keinen Umständen schreibende Zugriffe durchgeführt


Beispiel:
- Client fragt Datei a an, die in der Quelle existier -> s3proxy holt Datei von Quelle und gibt sie an Client. Ggf. als Stream oder mit Zwischenspeichern
- Client fragt Datei b an, die nicht auf der Quelle existiert -> Fehlermeldung
- Client schreib Datei c, die nicht auf der Quelle existiert -> s3proxy speicher die Datei lokal im eigenen Filesystem und merkt sich die Existenz
- Client liest danach Datei c -> s3proxy bedient den Client aus dem eigenen Layer
- Client schreibt Datei d, die auf der Quelle existier -> s3proxy speichert die Datei lokal im eigenen Filesystem und merkt sich die Existenz
- Client liest danach Datei d -> s3proxy bedient den Client aus dem eigenen Layer

Tests:
- docker image mit seawweedfs als quellsystem
- Befüllen der Quelle mit zufälligen Testdaten
- Abfragen s3proxy mit verschiedenen Szenarien und Prüfung ob die richtigen Dateien ausgeliefert werden
- Prüfen, ob Daten im Quellsysten verändert wurden



